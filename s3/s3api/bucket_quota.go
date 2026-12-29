package s3api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/s3api/s3err"
)

const (
	// defaultBucketQuotaRefreshInterval bounds how stale a bucket's cached
	// master collection accounting and quota limit may be before the next
	// write refreshes them on demand.
	defaultBucketQuotaRefreshInterval = 5 * time.Second
)

// bucketQuotaSource reads authoritative per-bucket quota limits and
// per-collection logical usage. Production wires S3ApiServer (filer bucket
// entry + master topology collection accounting); tests may inject a mock.
type bucketQuotaSource interface {
	GetBucketQuota(ctx context.Context, bucket string) (quota int64, err error)
	GetCollectionSize(ctx context.Context, bucket string) (usedBytes int64, err error)
}

// s3aQuotaSource adapts S3ApiServer to bucketQuotaSource using the bucket
// directory entry's Quota field and master topology CollectionInfo accounting.
type s3aQuotaSource struct {
	s3a *S3ApiServer
}

func (s *s3aQuotaSource) GetBucketQuota(_ context.Context, bucket string) (int64, error) {
	entry, err := s.s3a.getBucketEntry(bucket)
	if err != nil || entry == nil {
		return 0, err
	}
	return entry.Quota, nil
}

func (s *s3aQuotaSource) GetCollectionSize(ctx context.Context, bucket string) (int64, error) {
	infos, err := s.s3a.collectCollectionInfoFromMaster(ctx)
	if err != nil {
		return 0, err
	}
	col := s.s3a.getCollectionName(bucket)
	if info, ok := infos[col]; ok && info != nil {
		return int64(info.Size), nil
	}
	return 0, nil
}

type bucketQuotaState struct {
	mu             sync.Mutex
	quota          int64     // <= 0 means quota disabled
	baselineBytes  int64     // authoritative logical bytes from master collection accounting
	committedDelta int64     // bytes committed locally since baselineAt
	inFlightBytes  int64     // bytes reserved by currently active uploads
	lastRefresh    time.Time // when quota & baselineBytes were last refreshed
	refreshing     bool      // singleflight guard for on-demand refresh
	needsRefresh   bool      // set after deletes so freed space is observed promptly
	initialized    bool
}

// bucketQuotaEnforcer enforces per-bucket byte quotas at S3 write time while
// reconciling with master per-bucket collection accounting within seconds.
//
// Multi-gateway overshoot bound:
// Each S3 gateway tracks committedDelta and inFlightBytes in its own memory and
// reconciles baselineBytes from master collection accounting at most every
// refreshInterval (defaultBucketQuotaRefreshInterval = 5s). With N independent
// gateways writing concurrently to a bucket of quota Q and master baseline B
// (remaining headroom R = max(0, Q - B)):
//   - Within a single refresh window before master accounting catches up, each
//     gateway independently admits up to R bytes of sized writes, so across N
//     gateways total admitted bytes are bounded by N*R and overshoot above Q is
//     bounded by (N - 1)*R.
//   - Once refreshInterval elapses and master reports the committed collection
//     size (>= Q), every gateway refreshes baselineBytes and rejects further
//     writes with QuotaExceeded (HTTP 403).
type bucketQuotaEnforcer struct {
	source          bucketQuotaSource
	refreshInterval time.Duration
	now             func() time.Time

	mu      sync.RWMutex
	buckets map[string]*bucketQuotaState
}

func newBucketQuotaEnforcer(source bucketQuotaSource) *bucketQuotaEnforcer {
	return &bucketQuotaEnforcer{
		source:          source,
		refreshInterval: defaultBucketQuotaRefreshInterval,
		now:             time.Now,
		buckets:         make(map[string]*bucketQuotaState),
	}
}

func (e *bucketQuotaEnforcer) stateFor(bucket string) *bucketQuotaState {
	e.mu.RLock()
	st, ok := e.buckets[bucket]
	e.mu.RUnlock()
	if ok {
		return st
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if st, ok = e.buckets[bucket]; ok {
		return st
	}
	st = &bucketQuotaState{}
	e.buckets[bucket] = st
	return st
}

// refreshIfNeeded refreshes a bucket's quota limit and collection usage from
// the authoritative source when uninitialized, marked dirty, or stale.
func (e *bucketQuotaEnforcer) refreshIfNeeded(ctx context.Context, bucket string, st *bucketQuotaState) {
	if e.source == nil {
		return
	}
	now := e.now()
	st.mu.Lock()
	stale := !st.initialized || st.needsRefresh || now.Sub(st.lastRefresh) >= e.refreshInterval
	if !stale || st.refreshing {
		st.mu.Unlock()
		return
	}
	st.refreshing = true
	deltaBefore := st.committedDelta
	st.mu.Unlock()

	quota, qErr := e.source.GetBucketQuota(ctx, bucket)
	var used int64
	var uErr error
	if qErr == nil && quota > 0 {
		used, uErr = e.source.GetCollectionSize(ctx, bucket)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	st.refreshing = false
	if qErr != nil {
		glog.V(2).Infof("bucket quota refresh failed for %s (quota): %v", bucket, qErr)
		return
	}
	st.quota = quota
	st.initialized = true
	st.needsRefresh = false
	st.lastRefresh = e.now()
	if quota <= 0 {
		st.baselineBytes = 0
		st.committedDelta = 0
		return
	}
	if uErr != nil {
		glog.V(2).Infof("bucket quota refresh failed for %s (usage): %v", bucket, uErr)
		return
	}
	st.baselineBytes = used
	// Subtract only the committed delta that existed before the master RPC began,
	// preserving any writes that completed while the RPC was in flight.
	if st.committedDelta >= deltaBefore {
		st.committedDelta -= deltaBefore
	} else {
		st.committedDelta = 0
	}
}

// SyncFromMaster updates all buckets' quota limits and baseline collection
// accounting from the periodic master topology snapshot.
func (e *bucketQuotaEnforcer) SyncFromMaster(buckets []*filer_pb.Entry, collectionInfos map[string]*CollectionInfo, getCollection func(string) string) {
	if e == nil {
		return
	}
	now := e.now()
	for _, b := range buckets {
		if b == nil || b.Name == "" {
			continue
		}
		var used int64
		if getCollection != nil {
			if info, ok := collectionInfos[getCollection(b.Name)]; ok && info != nil {
				used = int64(info.Size)
			}
		}
		st := e.stateFor(b.Name)
		st.mu.Lock()
		st.quota = b.Quota
		st.baselineBytes = used
		st.committedDelta = 0
		st.needsRefresh = false
		st.initialized = true
		st.lastRefresh = now
		st.mu.Unlock()
	}
}

// MarkDirty marks a bucket for immediate refresh on the next write (e.g., after
// a successful object deletion so reclaimed space is observed promptly).
func (e *bucketQuotaEnforcer) MarkDirty(bucket string) {
	if e == nil || bucket == "" {
		return
	}
	st := e.stateFor(bucket)
	st.mu.Lock()
	st.needsRefresh = true
	st.mu.Unlock()
}

// CheckAndReserve checks whether a write of contentLength bytes to bucket fits
// within the bucket's quota. When allowed, it reserves the bytes in flight and
// returns a release callback that must be invoked when the handler finishes.
// When rejected, it returns s3err.ErrQuotaExceeded.
func (e *bucketQuotaEnforcer) CheckAndReserve(ctx context.Context, bucket string, contentLength int64) (release func(succeeded bool, actualBytes int64), errCode s3err.ErrorCode) {
	if e == nil || bucket == "" {
		return nil, s3err.ErrNone
	}
	st := e.stateFor(bucket)
	e.refreshIfNeeded(ctx, bucket, st)

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.quota <= 0 {
		return nil, s3err.ErrNone
	}

	projected := st.baselineBytes + st.committedDelta + st.inFlightBytes
	if contentLength > 0 {
		if projected+contentLength > st.quota {
			return nil, s3err.ErrQuotaExceeded
		}
	} else if projected >= st.quota {
		return nil, s3err.ErrQuotaExceeded
	}

	reserved := contentLength
	if reserved < 0 {
		reserved = 0
	}
	st.inFlightBytes += reserved

	var released int32
	return func(succeeded bool, actualBytes int64) {
		if !atomic.CompareAndSwapInt32(&released, 0, 1) {
			return
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		st.inFlightBytes -= reserved
		if st.inFlightBytes < 0 {
			st.inFlightBytes = 0
		}
		if succeeded {
			committed := actualBytes
			if reserved > committed {
				committed = reserved
			}
			if committed > 0 {
				st.committedDelta += committed
			}
		}
	}, s3err.ErrNone
}

// isQuotaEnforcedWrite reports whether r is a data-writing S3 request that must
// be checked against the destination bucket's quota. Deletes and metadata-only
// configuration requests are never blocked so over-quota buckets can always
// reclaim space.
func isQuotaEnforcedWrite(r *http.Request, action string) bool {
	if action != s3_constants.ACTION_WRITE {
		return false
	}
	q := r.URL.Query()
	switch r.Method {
	case http.MethodPut:
		// Object metadata-only subresources do not add object payload bytes.
		if q.Has("tagging") || q.Has("acl") || q.Has("retention") || q.Has("legal-hold") {
			return false
		}
		// Bucket-level config PUTs (policy, cors, etc.) have no object key.
		_, object := s3_constants.GetBucketAndObject(r)
		if object == "" || object == "/" {
			return false
		}
		return true
	case http.MethodPost:
		// DeleteMultipleObjects (POST /{bucket}?delete) frees space.
		if q.Has("delete") {
			return false
		}
		if q.Has("uploads") || q.Has("uploadId") {
			return true
		}
		if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
			return true
		}
		return false
	default:
		return false
	}
}

// isQuotaFreeingDelete reports whether r deletes object data from a bucket.
func isQuotaFreeingDelete(r *http.Request, action string) bool {
	if action != s3_constants.ACTION_WRITE {
		return false
	}
	q := r.URL.Query()
	if r.Method == http.MethodPost && q.Has("delete") {
		return true
	}
	if r.Method == http.MethodDelete {
		if q.Has("tagging") || q.Has("policy") || q.Has("cors") || q.Has("lifecycle") || q.Has("encryption") || q.Has("publicAccessBlock") {
			return false
		}
		_, object := s3_constants.GetBucketAndObject(r)
		return object != "" && object != "/"
	}
	return false
}

// countingReadCloser tracks the total bytes read from a request body whose
// Content-Length was unknown (e.g. chunked transfer encoding).
type countingReadCloser struct {
	rc io.ReadCloser
	n  int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	if n > 0 {
		atomic.AddInt64(&c.n, int64(n))
	}
	return n, err
}

func (c *countingReadCloser) Close() error {
	return c.rc.Close()
}

func (c *countingReadCloser) BytesRead() int64 {
	return atomic.LoadInt64(&c.n)
}

// quotaStatusWriter captures the HTTP status code written by the downstream S3
// handler so quota accounting only commits bytes for 2xx responses.
type quotaStatusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *quotaStatusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *quotaStatusWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *quotaStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *quotaStatusWriter) statusCode() int {
	if !w.wroteHeader {
		return http.StatusOK
	}
	return w.status
}

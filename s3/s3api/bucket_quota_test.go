package s3api

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/s3api/s3err"
	s3server "hanzo.ai/s3/s3/server"
)

type mockBucketQuotaSource struct {
	mu     sync.RWMutex
	quotas map[string]int64
	used   map[string]int64
	calls  atomic.Int64
}

func newMockBucketQuotaSource() *mockBucketQuotaSource {
	return &mockBucketQuotaSource{
		quotas: make(map[string]int64),
		used:   make(map[string]int64),
	}
}

func (m *mockBucketQuotaSource) Set(bucket string, quota, used int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.quotas[bucket] = quota
	m.used[bucket] = used
}

func (m *mockBucketQuotaSource) GetBucketQuota(_ context.Context, bucket string) (int64, error) {
	m.calls.Add(1)
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.quotas[bucket], nil
}

func (m *mockBucketQuotaSource) GetCollectionSize(_ context.Context, bucket string) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.used[bucket], nil
}

func newQuotaTestRouter(t *testing.T, src bucketQuotaSource) (*mux.Router, *bucketQuotaEnforcer) {
	t.Helper()
	qe := newBucketQuotaEnforcer(src)
	cb := &CircuitBreaker{
		counters:    make(map[string]*int64),
		limitations: make(map[string]int64),
		quota:       qe,
	}

	okWrite := func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		w.WriteHeader(http.StatusOK)
	}
	okDelete := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}

	router := mux.NewRouter()
	bucket := router.PathPrefix("/{bucket}").Subrouter()
	putObj, _ := cb.Limit(okWrite, s3_constants.ACTION_WRITE)
	delObj, _ := cb.Limit(okDelete, s3_constants.ACTION_WRITE)
	delMulti, _ := cb.Limit(okWrite, s3_constants.ACTION_WRITE)
	putPolicy, _ := cb.Limit(okWrite, s3_constants.ACTION_WRITE)
	postPolicy, _ := cb.Limit(okWrite, s3_constants.ACTION_WRITE)

	bucket.Methods(http.MethodPut).Path("/{object:.+}").Queries("tagging", "").HandlerFunc(putObj)
	bucket.Methods(http.MethodPut).Path("/{object:.+}").Queries("partNumber", "{partNumber:[0-9]+}", "uploadId", "{uploadId:.*}").HandlerFunc(putObj)
	bucket.Methods(http.MethodPut).Path("/{object:.+}").HandlerFunc(putObj)
	bucket.Methods(http.MethodDelete).Path("/{object:.+}").HandlerFunc(delObj)
	bucket.Methods(http.MethodPost).Queries("delete", "").HandlerFunc(delMulti)
	bucket.Methods(http.MethodPut).Queries("policy", "").HandlerFunc(putPolicy)
	bucket.Methods(http.MethodPost).HeadersRegexp("Content-Type", "multipart/form-data*").HandlerFunc(postPolicy)

	return router, qe
}

func assertQuotaExceededResponse(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code == http.StatusInternalServerError {
		t.Fatalf("quota rejection must not return HTTP 500; got 500 body=%s", rec.Body.String())
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 Forbidden for QuotaExceeded, got %d body=%s", rec.Code, rec.Body.String())
	}
	var errResp s3err.RESTErrorResponse
	if err := xml.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("expected valid S3 XML error body, unmarshal failed: %v (body=%s)", err, rec.Body.String())
	}
	if errResp.Code != "QuotaExceeded" {
		t.Fatalf("expected S3 error Code QuotaExceeded, got %q", errResp.Code)
	}
	if !strings.Contains(strings.ToLower(errResp.Message), "quota") {
		t.Fatalf("expected S3 error Message to describe quota, got %q", errResp.Message)
	}
}

func TestQuotaExceededS3ErrorResponse(t *testing.T) {
	apiErr := s3err.GetAPIError(s3err.ErrQuotaExceeded)
	if apiErr.Code != "QuotaExceeded" {
		t.Fatalf("expected Code QuotaExceeded, got %q", apiErr.Code)
	}
	if apiErr.Description != "Bucket quota exceeded." {
		t.Fatalf("unexpected Description: %q", apiErr.Description)
	}
	if apiErr.HTTPStatusCode != http.StatusForbidden {
		t.Fatalf("expected HTTP 403, got %d", apiErr.HTTPStatusCode)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/org-a/obj.bin", nil)
	s3err.WriteErrorResponse(rec, req, s3err.ErrQuotaExceeded)
	assertQuotaExceededResponse(t, rec)
}

func TestBucketQuotaWriteTimeEnforcement50MiB(t *testing.T) {
	const (
		mib      = int64(1024 * 1024)
		quota    = 50 * mib
		objSize  = 10 * mib
		bucketNm = "org-a-bucket"
	)

	src := newMockBucketQuotaSource()
	src.Set(bucketNm, quota, 0)
	router, _ := newQuotaTestRouter(t, src)

	// Five 10 MiB PUTs fit exactly inside the 50 MiB quota.
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/%s/obj-%d.bin", bucketNm, i), http.NoBody)
		req.ContentLength = objSize
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %d (<= 50 MiB): expected 200, got %d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	// Sixth 10 MiB PUT must be rejected immediately at write time with S3 QuotaExceeded (zero overshoot).
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/%s/obj-overflow.bin", bucketNm), http.NoBody)
	req.ContentLength = objSize
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assertQuotaExceededResponse(t, rec)
}

func TestBucketQuotaConcurrentUploadsZeroOvershoot(t *testing.T) {
	const (
		mib      = int64(1024 * 1024)
		quota    = 50 * mib
		objSize  = 10 * mib
		workers  = 12
		bucketNm = "org-concurrent"
	)

	src := newMockBucketQuotaSource()
	src.Set(bucketNm, quota, 0)
	qe := newBucketQuotaEnforcer(src)

	var okCount, rejectedCount atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			release, code := qe.CheckAndReserve(context.Background(), bucketNm, objSize)
			if code == s3err.ErrQuotaExceeded {
				rejectedCount.Add(1)
				return
			}
			if code != s3err.ErrNone {
				t.Errorf("unexpected error code: %v", code)
				return
			}
			time.Sleep(5 * time.Millisecond)
			release(true, objSize)
			okCount.Add(1)
		}()
	}
	close(start)
	wg.Wait()

	if okCount.Load() != 5 {
		t.Fatalf("expected exactly 5 concurrent uploads to succeed within 50 MiB, got %d", okCount.Load())
	}
	if rejectedCount.Load() != workers-5 {
		t.Fatalf("expected %d concurrent uploads rejected with QuotaExceeded, got %d", workers-5, rejectedCount.Load())
	}
}

func TestBucketQuotaUnknownContentLengthBoundedOvershoot(t *testing.T) {
	const (
		quota    = int64(1024)
		bucketNm = "org-chunked"
	)

	src := newMockBucketQuotaSource()
	src.Set(bucketNm, quota, 900)
	router, _ := newQuotaTestRouter(t, src)

	// Streaming upload with unknown Content-Length (-1) is allowed while projected (900) < quota (1024);
	// its 512-byte body pushes usage to 1412 (overshoot <= one object).
	payload := bytes.Repeat([]byte("a"), 512)
	req1 := httptest.NewRequest(http.MethodPut, "/"+bucketNm+"/stream-1", io.NopCloser(bytes.NewReader(payload)))
	req1.ContentLength = -1
	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first streaming upload below quota should succeed, got %d", rec1.Code)
	}

	// Next streaming upload sees committedDelta (900 + 512 = 1412 >= 1024) and is rejected immediately.
	req2 := httptest.NewRequest(http.MethodPut, "/"+bucketNm+"/stream-2", io.NopCloser(bytes.NewReader(payload)))
	req2.ContentLength = -1
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	assertQuotaExceededResponse(t, rec2)
}

func TestBucketQuotaPerOrgIsolation(t *testing.T) {
	const mib = int64(1024 * 1024)

	src := newMockBucketQuotaSource()
	src.Set("org-alpha", 20*mib, 0)
	src.Set("org-beta", 40*mib, 0)
	router, _ := newQuotaTestRouter(t, src)

	// Fill org-alpha to 20 MiB.
	reqA1 := httptest.NewRequest(http.MethodPut, "/org-alpha/a1", http.NoBody)
	reqA1.ContentLength = 20 * mib
	recA1 := httptest.NewRecorder()
	router.ServeHTTP(recA1, reqA1)
	if recA1.Code != http.StatusOK {
		t.Fatalf("org-alpha first upload expected 200, got %d", recA1.Code)
	}

	// Further writes to org-alpha fail with QuotaExceeded.
	reqA2 := httptest.NewRequest(http.MethodPut, "/org-alpha/a2", http.NoBody)
	reqA2.ContentLength = 1 * mib
	recA2 := httptest.NewRecorder()
	router.ServeHTTP(recA2, reqA2)
	assertQuotaExceededResponse(t, recA2)

	// org-beta has its own 40 MiB quota and is unaffected by org-alpha.
	reqB1 := httptest.NewRequest(http.MethodPut, "/org-beta/b1", http.NoBody)
	reqB1.ContentLength = 30 * mib
	recB1 := httptest.NewRecorder()
	router.ServeHTTP(recB1, reqB1)
	if recB1.Code != http.StatusOK {
		t.Fatalf("org-beta upload within its own 40 MiB quota expected 200, got %d", recB1.Code)
	}

	// Exceeding org-beta's own 40 MiB quota is rejected.
	reqB2 := httptest.NewRequest(http.MethodPut, "/org-beta/b2", http.NoBody)
	reqB2.ContentLength = 15 * mib
	recB2 := httptest.NewRecorder()
	router.ServeHTTP(recB2, reqB2)
	assertQuotaExceededResponse(t, recB2)
}

func TestBucketQuotaDeleteAndMetadataAllowedWhenOverQuota(t *testing.T) {
	const (
		mib      = int64(1024 * 1024)
		bucketNm = "org-reclaim"
	)

	src := newMockBucketQuotaSource()
	src.Set(bucketNm, 10*mib, 10*mib)
	router, _ := newQuotaTestRouter(t, src)

	// Write is blocked when at quota.
	putReq := httptest.NewRequest(http.MethodPut, "/"+bucketNm+"/blocked.bin", http.NoBody)
	putReq.ContentLength = 1 * mib
	putRec := httptest.NewRecorder()
	router.ServeHTTP(putRec, putReq)
	assertQuotaExceededResponse(t, putRec)

	// Bucket policy & object tagging PUTs are metadata-only and remain allowed.
	polReq := httptest.NewRequest(http.MethodPut, "/"+bucketNm+"?policy", strings.NewReader("{}"))
	polRec := httptest.NewRecorder()
	router.ServeHTTP(polRec, polReq)
	if polRec.Code != http.StatusOK {
		t.Fatalf("PutBucketPolicy must remain allowed when over quota, got %d", polRec.Code)
	}

	tagReq := httptest.NewRequest(http.MethodPut, "/"+bucketNm+"/existing?tagging", strings.NewReader("<Tagging/>"))
	tagRec := httptest.NewRecorder()
	router.ServeHTTP(tagRec, tagReq)
	if tagRec.Code != http.StatusOK {
		t.Fatalf("PutObjectTagging must remain allowed when over quota, got %d", tagRec.Code)
	}

	// DeleteObject & DeleteMultipleObjects remain allowed when over quota and mark bucket dirty.
	delReq := httptest.NewRequest(http.MethodDelete, "/"+bucketNm+"/old.bin", nil)
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DeleteObject must remain allowed when over quota, got %d", delRec.Code)
	}

	delMultiReq := httptest.NewRequest(http.MethodPost, "/"+bucketNm+"?delete", strings.NewReader("<Delete/>"))
	delMultiRec := httptest.NewRecorder()
	router.ServeHTTP(delMultiRec, delMultiReq)
	if delMultiRec.Code != http.StatusOK {
		t.Fatalf("DeleteMultipleObjects must remain allowed when over quota, got %d", delMultiRec.Code)
	}

	// Once master collection accounting reflects freed space, next write refreshes immediately and succeeds.
	src.Set(bucketNm, 10*mib, 2*mib)
	putReq2 := httptest.NewRequest(http.MethodPut, "/"+bucketNm+"/after-delete.bin", http.NoBody)
	putReq2.ContentLength = 5 * mib
	putRec2 := httptest.NewRecorder()
	router.ServeHTTP(putRec2, putReq2)
	if putRec2.Code != http.StatusOK {
		t.Fatalf("upload after freeing space expected 200, got %d body=%s", putRec2.Code, putRec2.Body.String())
	}
}

func TestBucketQuotaDisabledAndSyncFromMaster(t *testing.T) {
	const mib = int64(1024 * 1024)

	src := newMockBucketQuotaSource()
	src.Set("unlimited", 0, 500*mib)
	src.Set("disabled-neg", -10*mib, 500*mib)
	qe := newBucketQuotaEnforcer(src)

	for _, b := range []string{"unlimited", "disabled-neg"} {
		release, code := qe.CheckAndReserve(context.Background(), b, 100*mib)
		if code != s3err.ErrNone || release != nil {
			t.Fatalf("bucket %s with quota disabled should allow immediately, got code=%v release=%v", b, code, release != nil)
		}
	}

	// SyncFromMaster keeps per-bucket collection accounting authoritative.
	buckets := []*filer_pb.Entry{
		{Name: "org-synced", Quota: 30 * mib},
	}
	collectionInfos := map[string]*CollectionInfo{
		"col-org-synced": {Size: float64(28 * mib)},
	}
	qe.SyncFromMaster(buckets, collectionInfos, func(b string) string { return "col-" + b })

	// 5 MiB upload exceeds 28 + 5 = 33 > 30 MiB.
	if _, code := qe.CheckAndReserve(context.Background(), "org-synced", 5*mib); code != s3err.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded after SyncFromMaster, got %v", code)
	}
	// 2 MiB upload fits 28 + 2 = 30 <= 30 MiB.
	release, code := qe.CheckAndReserve(context.Background(), "org-synced", 2*mib)
	if code != s3err.ErrNone || release == nil {
		t.Fatalf("expected 2 MiB upload to fit exact remaining quota, got code=%v", code)
	}
	release(true, 2*mib)
}

func TestMapCopyErrorReadOnlyReturnsQuotaExceeded(t *testing.T) {
	s3a := &S3ApiServer{}
	wrapped := fmt.Errorf("%w: /buckets/org-a/ (e.g. bucket over quota)", s3server.ErrReadOnly)
	if got := s3a.mapCopyErrorToS3Error(wrapped); got != s3err.ErrQuotaExceeded {
		t.Fatalf("expected ErrQuotaExceeded for wrapped ErrReadOnly, got %v", got)
	}
}

func TestBucketQuotaMultiGatewayOvershootBound(t *testing.T) {
	const (
		mib      = int64(1024 * 1024)
		numGWs   = 4
		quota    = 100 * mib
		baseline = 80 * mib // remaining headroom R = 20 MiB per gateway before refresh
		headroom = quota - baseline
		bucketNm = "org-multi-gw"
	)

	src := newMockBucketQuotaSource()
	src.Set(bucketNm, quota, baseline)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	gws := make([]*bucketQuotaEnforcer, numGWs)
	for i := range numGWs {
		qe := newBucketQuotaEnforcer(src)
		qe.now = nowFn
		gws[i] = qe
	}

	// Within one refresh window, each of the N gateways independently sees R = 20 MiB
	// of headroom. Each admits 2x 10 MiB and rejects a 3rd 10 MiB write.
	var totalAccepted int64
	for i, qe := range gws {
		for j := range 2 {
			rel, code := qe.CheckAndReserve(context.Background(), bucketNm, 10*mib)
			if code != s3err.ErrNone || rel == nil {
				t.Fatalf("gw[%d] write %d within headroom should succeed, got %v", i, j, code)
			}
			rel(true, 10*mib)
			totalAccepted += 10 * mib
		}
		if _, code := qe.CheckAndReserve(context.Background(), bucketNm, 1*mib); code != s3err.ErrQuotaExceeded {
			t.Fatalf("gw[%d] write exceeding local headroom should fail with QuotaExceeded, got %v", i, code)
		}
	}

	// Total accepted across N gateways is bounded by N*R; overshoot above Q is bounded by (N-1)*R.
	if totalAccepted > int64(numGWs)*headroom {
		t.Fatalf("total accepted %d exceeded N*R bound %d", totalAccepted, int64(numGWs)*headroom)
	}
	overshoot := (baseline + totalAccepted) - quota
	maxOvershoot := int64(numGWs-1) * headroom
	if overshoot != maxOvershoot {
		t.Fatalf("expected worst-case multi-gateway overshoot %d ((N-1)*R), got %d", maxOvershoot, overshoot)
	}

	// Master collection accounting catches up and refreshInterval elapses.
	src.Set(bucketNm, quota, baseline+totalAccepted)
	clockMu.Lock()
	now = now.Add(defaultBucketQuotaRefreshInterval + time.Second)
	clockMu.Unlock()

	// After refresh, every gateway sees authoritative usage >= Q and rejects writes.
	for i, qe := range gws {
		if _, code := qe.CheckAndReserve(context.Background(), bucketNm, 1); code != s3err.ErrQuotaExceeded {
			t.Fatalf("gw[%d] after master refresh should reject with QuotaExceeded, got %v", i, code)
		}
	}
}

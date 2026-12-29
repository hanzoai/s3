// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"hanzo.ai/ttl"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/security"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/types"
	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/util/chunk_cache"
	util_http "hanzo.ai/s3/s3/util/http"
	"hanzo.ai/s3/s3/wdclient"
)

const (
	defaultBucketsPath       = "/buckets"
	defaultChunkSize   int32 = 8 * 1024 * 1024 // 8 MiB (matches s3api_object_handlers_put.go)
	defaultSmallLimit  int64 = 4 * 1024        // 4 KiB (matches s3api_object_handlers_put.go)
	defaultMaxKeys           = 1000
	defaultMaxParts          = 1000
	defaultFileMode          = uint32(0644)
	multipartPartExt         = ".part"
	defaultMinPartSize        int64 = 5 * 1024 * 1024 // 5 MiB S3 standard
	maxMultipartPartNo              = 10000
	objectWriteRouteKeyPrefix       = "s3.object.write:"
	unreachableOwnerTTL             = 2 * time.Second
)

// errObjectTxnApplication marks an application-level (non-transport) error
// returned inside ObjectTransactionResponse so failover does not misclassify
// a reachable filer as unhealthy or retry against a stale replica.
var errObjectTxnApplication = errors.New("object transaction error")

// FilerStoreOptions configures a chunked volume-backed FilerStore.
type FilerStoreOptions struct {
	Filers                    []pb.ServerAddress
	DialOption                pb.DialOption
	BucketsPath               string
	DataCenter                string
	FilerGroup                string
	Cipher                    bool
	DefaultFileMode           uint32
	ChunkSize                 int32
	SmallFileLimit            int64 // <=0 disables inline storage (always chunked to volumes)
	DisableSmallInline        bool
	AllowDeleteBucketNotEmpty bool
	// MinPartSize sets the minimum byte size for non-final multipart parts.
	// 0 defaults to 5 MiB (AWS S3 standard); negative disables the check.
	MinPartSize int64

	// Optional shared engine handles from S3ApiServer (avoids duplicate
	// vidMap / ReaderCache instances when running in-process alongside :9000
	// and shares the master-synchronized LockRing for linearizable reads/writes).
	FilerClient *wdclient.FilerClient
	ReaderCache *filer.ReaderCache
	LockClient  *cluster.LockClient

	// Optional test/embedding hooks.
	WithFilerClientFn func(streaming bool, fn func(filer_pb.HanzoFilerClient) error) error
	LookupFileIdFn    wdclient.LookupFileIdFunctionType
	UploadFunc        func(ctx context.Context, data []byte, opt *operation.UploadOption) (*operation.UploadResult, error)
}

// FilerStore is the production ObjectStore backing the native ZAP S3 service
// (:18901). It uses the exact same filer namespace (/buckets/<bucket>/<key>),
// chunked volume storage (AssignVolume + UploadReaderInChunks + ChunkReadAt),
// ETag/metadata layout, and multipart upload directory layout (.uploads/) as
// the HTTP S3 gateway (:9000), guaranteeing byte-for-byte cross-compatibility.
type FilerStore struct {
	filers                    []pb.ServerAddress
	dialOption                pb.DialOption
	bucketsPath               string
	dataCenter                string
	filerGroup                string
	cipher                    bool
	defaultFileMode           uint32
	chunkSize                 int32
	smallFileLimit            int64
	saveSmallInline           bool
	allowDeleteBucketNotEmpty bool
	minPartSize               int64

	filerClient           *wdclient.FilerClient
	readerCache           *filer.ReaderCache
	lockClient            *cluster.LockClient
	unreachableOwnersOnce sync.Once
	unreachableOwners     *ttl.Cache[pb.ServerAddress, struct{}]
	chunkCache            *fidChunkCache
	lookupFileIdFn        wdclient.LookupFileIdFunctionType
	withFilerClientFn     func(streaming bool, fn func(filer_pb.HanzoFilerClient) error) error
	withFilerAddrFn       func(addr pb.ServerAddress, streaming bool, fn func(filer_pb.HanzoFilerClient) error) error
	uploadFunc            func(ctx context.Context, data []byte, opt *operation.UploadOption) (*operation.UploadResult, error)

	keyLocks    [1024]sync.Mutex
	bucketCache sync.Map // string (bucket) -> uint64 (filer.BucketMutationGen)

	fidBatchMu sync.Mutex
	fidBatches map[string]*fidBatch
}

type fidBatch struct {
	vid       needle.VolumeId
	nextKey   types.NeedleId
	remaining uint64
	url       string
	publicUrl string
	expiresAt time.Time
}

// NewFilerStore targets the given filer(s) with default production options
// (8 MiB volume chunks, 4 KiB inline threshold, /buckets root).
func NewFilerStore(filers []pb.ServerAddress, dialOption pb.DialOption) *FilerStore {
	return NewFilerStoreWithOptions(FilerStoreOptions{
		Filers:     filers,
		DialOption: dialOption,
	})
}

var initGlobalHTTPClientOnce sync.Once

func ensureGlobalHTTPClient() {
	initGlobalHTTPClientOnce.Do(func() {
		if util_http.GetGlobalHttpClient() == nil {
			util_http.InitGlobalHttpClient()
		}
	})
}

// NewFilerStoreWithOptions constructs a FilerStore with explicit options.
func NewFilerStoreWithOptions(opts FilerStoreOptions) *FilerStore {
	ensureGlobalHTTPClient()
	bucketsPath := strings.TrimRight(opts.BucketsPath, "/")
	if bucketsPath == "" {
		bucketsPath = defaultBucketsPath
	}
	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	smallLimit := opts.SmallFileLimit
	saveInline := !opts.DisableSmallInline && !opts.Cipher
	if smallLimit == 0 && saveInline {
		smallLimit = defaultSmallLimit
	} else if smallLimit < 0 {
		saveInline = false
		smallLimit = 0
	}
	fileMode := opts.DefaultFileMode
	if fileMode == 0 {
		fileMode = defaultFileMode
	}
	minPartSize := opts.MinPartSize
	if minPartSize == 0 {
		minPartSize = defaultMinPartSize
	} else if minPartSize < 0 {
		minPartSize = 0
	}

	fs := &FilerStore{
		filers:                    opts.Filers,
		dialOption:                opts.DialOption,
		bucketsPath:               bucketsPath,
		dataCenter:                opts.DataCenter,
		filerGroup:                opts.FilerGroup,
		cipher:                    opts.Cipher,
		defaultFileMode:           fileMode,
		chunkSize:                 chunkSize,
		smallFileLimit:            smallLimit,
		saveSmallInline:           saveInline,
		allowDeleteBucketNotEmpty: opts.AllowDeleteBucketNotEmpty,
		minPartSize:               minPartSize,
		filerClient:               opts.FilerClient,
		readerCache:               opts.ReaderCache,
		lockClient:                opts.LockClient,
		lookupFileIdFn:            opts.LookupFileIdFn,
		withFilerClientFn:         opts.WithFilerClientFn,
		uploadFunc:                opts.UploadFunc,
	}

	if fs.filerClient == nil && fs.withFilerClientFn == nil && len(fs.filers) > 0 {
		fs.filerClient = wdclient.NewFilerClient(fs.filers, fs.dialOption, fs.dataCenter)
	}
	if fs.lookupFileIdFn == nil {
		if fs.filerClient != nil {
			fs.lookupFileIdFn = fs.filerClient.GetLookupFileIdFunction()
		} else {
			fs.lookupFileIdFn = fs.lookupFileIdViaFiler
		}
	}
	if fs.readerCache == nil {
		fs.readerCache = filer.NewReaderCache(64, (*chunk_cache.TieredChunkCache)(nil), fs.lookupFileIdFn)
	}
	fs.chunkCache = newFidChunkCache(0)
	return fs
}

// --- filer_pb.FilerClient interface & LockRing routing ---

func (f *FilerStore) WithFilerClient(streamingMode bool, fn func(filer_pb.HanzoFilerClient) error) error {
	return f.withFilerClientFailoverTrack("", streamingMode, nil, fn)
}

func (f *FilerStore) callFilerAddr(addr pb.ServerAddress, streamingMode bool, fn func(filer_pb.HanzoFilerClient) error) error {
	if f.withFilerAddrFn != nil {
		return f.withFilerAddrFn(addr, streamingMode, fn)
	}
	return pb.WithFilerClient(streamingMode, 0, addr, f.dialOption, fn)
}

func (f *FilerStore) hasMultipleFilers() bool {
	if f.filerClient != nil && len(f.filerClient.GetAllFilers()) > 1 {
		return true
	}
	return len(f.filers) > 1
}

func (f *FilerStore) unreachableOwnerCache() *ttl.Cache[pb.ServerAddress, struct{}] {
	f.unreachableOwnersOnce.Do(func() {
		f.unreachableOwners = ttl.New[pb.ServerAddress, struct{}](512, unreachableOwnerTTL)
	})
	return f.unreachableOwners
}

func (f *FilerStore) markOwnerUnreachable(owner pb.ServerAddress) {
	if owner == "" {
		return
	}
	f.unreachableOwnerCache().Set(owner, struct{}{})
}

func (f *FilerStore) ownerRecentlyUnreachable(owner pb.ServerAddress) bool {
	if owner == "" {
		return false
	}
	_, ok := f.unreachableOwnerCache().Get(owner)
	return ok
}

func (f *FilerStore) objectRouteKey(bucket, normKey string) string {
	return objectWriteRouteKeyPrefix + f.objectFullPath(bucket, normKey)
}

func (f *FilerStore) routableWriteOwner(bucket, normKey string) pb.ServerAddress {
	if normKey == "" || f.lockClient == nil {
		return ""
	}
	return f.lockClient.PrimaryForKey(f.objectRouteKey(bucket, normKey))
}

func (f *FilerStore) priorWriteOwner(bucket, normKey string) pb.ServerAddress {
	if normKey == "" || f.lockClient == nil {
		return ""
	}
	return f.lockClient.PriorOwnerForKey(f.objectRouteKey(bucket, normKey))
}

func (f *FilerStore) preferredOwnerForKey(bucket, normKey string) pb.ServerAddress {
	owner := f.routableWriteOwner(bucket, normKey)
	if owner == "" || f.ownerRecentlyUnreachable(owner) {
		return ""
	}
	return owner
}

// withFilerClientFailoverTrack runs fn against preferred (if set) first, then
// the remaining filers (current, then peers) with healthy ones before unhealthy.
// Failover is for transport errors only: an authoritative filer response
// (including ErrNotFound and ErrPreconditionFailed) returns immediately so a
// stale replica never masks the LockRing owner's state. A preferred hit does
// not change currentFiler because ownership is per-key.
func (f *FilerStore) withFilerClientFailoverTrack(preferred pb.ServerAddress, streamingMode bool, hitAddr *pb.ServerAddress, fn func(filer_pb.HanzoFilerClient) error) error {
	if f.withFilerClientFn != nil && f.withFilerAddrFn == nil {
		return f.withFilerClientFn(streamingMode, fn)
	}
	if f.filerClient == nil && f.withFilerAddrFn == nil && preferred == "" {
		return pb.WithOneOfGrpcFilerClients(streamingMode, f.filers, f.dialOption, fn)
	}

	var currentFiler pb.ServerAddress
	var allFilers []pb.ServerAddress
	if f.filerClient != nil {
		currentFiler = f.filerClient.GetCurrentFiler()
		allFilers = f.filerClient.GetAllFilers()
	}
	if len(allFilers) == 0 {
		allFilers = f.filers
	}
	if len(allFilers) == 0 && currentFiler == "" && preferred == "" {
		return fmt.Errorf("no filer addresses configured")
	}

	// Build deduplicated candidate list using ServerAddress.Equals so
	// "host:8888" and "host:8888.18888" do not get tried twice.
	candidates := make([]pb.ServerAddress, 0, len(allFilers)+2)
	addCandidate := func(addr pb.ServerAddress) {
		if addr == "" {
			return
		}
		for _, existing := range candidates {
			if existing.Equals(addr) {
				return
			}
		}
		candidates = append(candidates, addr)
	}
	addCandidate(preferred)
	addCandidate(currentFiler)
	for _, addr := range allFilers {
		addCandidate(addr)
	}

	// preferred (the routed LockRing owner) is tried first even when health-flagged,
	// so a replica's authoritative NotFound can't mask a write that only reached
	// the owner. Recently-unreachable owners are deferred to the tail.
	var healthy, unhealthy []pb.ServerAddress
	for _, addr := range candidates {
		if preferred != "" && addr.Equals(preferred) {
			continue
		}
		isUnhealthy := f.ownerRecentlyUnreachable(addr)
		if !isUnhealthy && f.filerClient != nil {
			isUnhealthy = f.filerClient.ShouldSkipUnhealthyFiler(addr)
		}
		if isUnhealthy {
			unhealthy = append(unhealthy, addr)
		} else {
			healthy = append(healthy, addr)
		}
	}
	ordered := make([]pb.ServerAddress, 0, len(candidates))
	if preferred != "" {
		ordered = append(ordered, preferred)
	}
	ordered = append(ordered, healthy...)
	ordered = append(ordered, unhealthy...)

	var lastErr error
	for _, addr := range ordered {
		err := f.callFilerAddr(addr, streamingMode, fn)
		if err == nil {
			if hitAddr != nil {
				*hitAddr = addr
			}
			if f.filerClient != nil {
				f.filerClient.RecordFilerSuccess(addr)
				if currentFiler != "" && !addr.Equals(currentFiler) && (preferred == "" || !addr.Equals(preferred)) {
					f.filerClient.SetCurrentFiler(addr)
				}
			}
			return nil
		}
		// Application-level filer errors are authoritative responses, not transport failures.
		if isAuthoritativeFilerErr(err) {
			if hitAddr != nil {
				*hitAddr = addr
			}
			if f.filerClient != nil {
				f.filerClient.RecordFilerSuccess(addr)
			}
			return err
		}
		if f.filerClient != nil {
			f.filerClient.RecordFilerFailure(addr)
		}
		if preferred != "" && addr.Equals(preferred) {
			f.markOwnerUnreachable(preferred)
		}
		lastErr = err
	}
	return lastErr
}

type routedFilerClient struct {
	store     *FilerStore
	preferred pb.ServerAddress
}

func (r routedFilerClient) WithFilerClient(streamingMode bool, fn func(filer_pb.HanzoFilerClient) error) error {
	return r.store.withFilerClientFailoverTrack(r.preferred, streamingMode, nil, fn)
}

func (r routedFilerClient) AdjustedUrl(location *filer_pb.Location) string {
	return r.store.AdjustedUrl(location)
}

func (r routedFilerClient) GetDataCenter() string {
	return r.store.GetDataCenter()
}

func (f *FilerStore) filerClientForKey(bucket, normKey string) filer_pb.FilerClient {
	if preferred := f.preferredOwnerForKey(bucket, normKey); preferred != "" {
		return routedFilerClient{store: f, preferred: preferred}
	}
	return f
}

func isAuthoritativeFilerErr(err error) bool {
	return errors.Is(err, filer_pb.ErrNotFound) ||
		errors.Is(err, filer_pb.ErrEntryAlreadyExists) ||
		errors.Is(err, filer_pb.ErrPreconditionFailed) ||
		errors.Is(err, filer_pb.ErrExistingIsDirectory) ||
		errors.Is(err, filer_pb.ErrExistingIsFile) ||
		errors.Is(err, filer_pb.ErrParentIsFile) ||
		errors.Is(err, filer_pb.ErrEntryNameTooLong) ||
		errors.Is(err, ErrPreconditionFailed) ||
		errors.Is(err, errObjectTxnApplication) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (f *FilerStore) AdjustedUrl(location *filer_pb.Location) string {
	if location == nil {
		return ""
	}
	return location.Url
}

func (f *FilerStore) GetDataCenter() string { return f.dataCenter }

func (f *FilerStore) lookupFileIdViaFiler(ctx context.Context, fileId string) ([]string, error) {
	parts := strings.SplitN(fileId, ",", 2)
	if len(parts) != 2 || parts[0] == "" {
		return nil, fmt.Errorf("invalid fileId %q", fileId)
	}
	vid := parts[0]
	var urls []string
	err := f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		resp, err := client.LookupVolume(ctx, &filer_pb.LookupVolumeRequest{VolumeIds: []string{vid}})
		if err != nil {
			return err
		}
		locs, ok := resp.LocationsMap[vid]
		if !ok || locs == nil || len(locs.Locations) == 0 {
			return fmt.Errorf("volume %s not found for fileId %s", vid, fileId)
		}
		for _, loc := range locs.Locations {
			u := loc.Url
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				u = "http://" + u
			}
			urls = append(urls, strings.TrimRight(u, "/")+"/"+fileId)
		}
		return nil
	})
	return urls, err
}

// --- Path & validation helpers ---

func validateBucketName(bucket string) error {
	if bucket == "" || strings.ContainsAny(bucket, "/\\") || bucket == "." || bucket == ".." || strings.HasPrefix(bucket, ".") {
		return Errorf(ErrInvalidArgument, "invalid bucket name %q", bucket)
	}
	return nil
}

func normalizeObjectKey(key string) (string, error) {
	k := strings.TrimPrefix(key, "/")
	if k == "" {
		return "", Errorf(ErrInvalidArgument, "object key must not be empty")
	}
	// Zero-allocation scan for any ".." path segment.
	for start := 0; start <= len(k); {
		slash := strings.IndexByte(k[start:], '/')
		var seg string
		if slash < 0 {
			seg = k[start:]
			start = len(k) + 1
		} else {
			seg = k[start : start+slash]
			start += slash + 1
		}
		if seg == ".." {
			return "", Errorf(ErrInvalidArgument, "invalid object key %q", key)
		}
	}
	return k, nil
}

func (f *FilerStore) bucketDir(bucket string) string {
	return f.bucketsPath + "/" + bucket
}

func (f *FilerStore) objectFullPath(bucket, key string) string {
	return f.bucketDir(bucket) + "/" + strings.TrimPrefix(key, "/")
}

func (f *FilerStore) objectDirAndName(bucket, key string) (string, string) {
	full := f.objectFullPath(bucket, key)
	i := strings.LastIndexByte(full, '/')
	return full[:i], full[i+1:]
}

func (f *FilerStore) uploadsDir(bucket string) string {
	return f.bucketDir(bucket) + "/" + s3_constants.MultipartUploadsFolder
}

func (f *FilerStore) collectionName(bucket string) string {
	if f.filerGroup == "" {
		return ""
	}
	return f.filerGroup + "_" + bucket
}

func keyLockIndex(bucket, key string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(bucket); i++ {
		h ^= uint32(bucket[i])
		h *= 16777619
	}
	h ^= '/'
	h *= 16777619
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return h & 1023
}

func (f *FilerStore) keyLock(bucket, key string) *sync.Mutex {
	return &f.keyLocks[keyLockIndex(bucket, key)]
}

func (f *FilerStore) lookupEntry(ctx context.Context, dir, name string) (*filer_pb.Entry, error) {
	var entry *filer_pb.Entry
	err := f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		resp, err := filer_pb.LookupEntry(ctx, client, &filer_pb.LookupDirectoryEntryRequest{
			Directory: dir,
			Name:      name,
		})
		if err != nil {
			return err
		}
		entry = resp.Entry
		return nil
	})
	return entry, err
}

func (f *FilerStore) lookupEntryOnFiler(ctx context.Context, addr pb.ServerAddress, dir, name string) (*filer_pb.Entry, error) {
	var entry *filer_pb.Entry
	err := f.callFilerAddr(addr, false, func(client filer_pb.HanzoFilerClient) error {
		resp, lookupErr := filer_pb.LookupEntry(ctx, client, &filer_pb.LookupDirectoryEntryRequest{
			Directory: dir,
			Name:      name,
		})
		if lookupErr != nil {
			return lookupErr
		}
		entry = resp.Entry
		return nil
	})
	return entry, err
}

// lookupObjectEntry resolves an object entry preferring the key's LockRing
// write owner (matching ObjectTransaction's RouteKey) so Get/Stat/pre-checks
// observe linearizable metadata matching conditional writes without waiting
// for async cross-filer replication. On ErrNotFound during a ring rebalance
// cooling-off window, it probes the prior owner once before returning NotFound.
func (f *FilerStore) lookupObjectEntry(ctx context.Context, bucket, normKey string) (*filer_pb.Entry, bool, error) {
	dir, name := f.objectDirAndName(bucket, normKey)
	owner := f.routableWriteOwner(bucket, normKey)
	if owner == "" {
		entry, err := f.lookupEntry(ctx, dir, name)
		return entry, false, err
	}

	preferred := owner
	if f.ownerRecentlyUnreachable(owner) {
		preferred = ""
	}

	var entry *filer_pb.Entry
	var hitAddr pb.ServerAddress
	err := f.withFilerClientFailoverTrack(preferred, false, &hitAddr, func(client filer_pb.HanzoFilerClient) error {
		resp, lookupErr := filer_pb.LookupEntry(ctx, client, &filer_pb.LookupDirectoryEntryRequest{
			Directory: dir,
			Name:      name,
		})
		if lookupErr != nil {
			return lookupErr
		}
		entry = resp.Entry
		return nil
	})

	if errors.Is(err, filer_pb.ErrNotFound) {
		if prior := f.priorWriteOwner(bucket, normKey); prior != "" && !prior.Equals(owner) {
			if priorEntry, priorErr := f.lookupEntryOnFiler(ctx, prior, dir, name); priorErr == nil {
				return priorEntry, true, nil
			}
		}
	}

	fromOwner := hitAddr != "" && hitAddr.Equals(owner)
	return entry, fromOwner, err
}

func (f *FilerStore) canUseCoherentBucketCache() bool {
	if f.withFilerClientFn != nil {
		return false
	}
	if pb.HasLocalFilerClient(f.filers) {
		return true
	}
	if f.filerClient != nil {
		return pb.HasLocalFilerClient(f.filerClient.GetAllFilers())
	}
	return false
}

func (f *FilerStore) requireBucket(ctx context.Context, bucket string) error {
	if err := validateBucketName(bucket); err != nil {
		return err
	}
	useCache := f.canUseCoherentBucketCache()
	var gen uint64
	if useCache {
		gen = filer.BucketMutationGen()
		if cached, ok := f.bucketCache.Load(bucket); ok && cached.(uint64) == gen {
			return nil
		}
	}
	entry, err := f.lookupEntry(ctx, f.bucketsPath, bucket)
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return Errorf(ErrNoSuchBucket, "bucket %q does not exist", bucket)
		}
		return err
	}
	if entry == nil || !entry.IsDirectory {
		return Errorf(ErrNoSuchBucket, "bucket %q does not exist", bucket)
	}
	if useCache {
		f.bucketCache.Store(strings.Clone(bucket), gen)
	}
	return nil
}

// --- Entry metadata helpers (100% parity with s3api) ---

func extractETag(entry *filer_pb.Entry) string {
	if entry == nil {
		return ""
	}
	if entry.Extended != nil {
		if et := entry.Extended[s3_constants.ExtETagKey]; len(et) > 0 {
			return strings.Trim(string(et), `"`)
		}
	}
	if et := filer.ETag(entry); et != "" {
		return strings.Trim(et, `"`)
	}
	if entry.Extended != nil {
		if et := entry.Extended["ETag"]; len(et) > 0 {
			return strings.Trim(string(et), `"`)
		}
	}
	return ""
}

func extractContentType(entry *filer_pb.Entry) string {
	if entry == nil {
		return "application/octet-stream"
	}
	if entry.Attributes != nil && entry.Attributes.Mime != "" {
		return entry.Attributes.Mime
	}
	if entry.Extended != nil {
		if ct := entry.Extended["Content-Type"]; len(ct) > 0 {
			return string(ct)
		}
	}
	return "application/octet-stream"
}

func extractMetadata(entry *filer_pb.Entry) (cacheControl string, meta map[string]string) {
	if entry == nil || len(entry.Extended) == 0 {
		return "", nil
	}
	if cc := entry.Extended["Cache-Control"]; len(cc) > 0 {
		cacheControl = string(cc)
	}
	const prefixLen = len(s3_constants.AmzUserMetaPrefix)
	for k, v := range entry.Extended {
		if len(k) <= prefixLen || !strings.EqualFold(k[:prefixLen], s3_constants.AmzUserMetaPrefix) {
			continue
		}
		if meta == nil {
			meta = make(map[string]string, 4)
		}
		meta[strings.ToLower(k[prefixLen:])] = string(v)
	}
	return cacheControl, meta
}

func applyPutMetadata(entry *filer_pb.Entry, opts PutOptions) {
	if opts.CacheControl == "" && len(opts.Metadata) == 0 {
		return
	}
	if entry.Extended == nil {
		entry.Extended = make(map[string][]byte, len(opts.Metadata)+2)
	}
	if opts.CacheControl != "" {
		entry.Extended["Cache-Control"] = []byte(opts.CacheControl)
	}
	for k, v := range opts.Metadata {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		ck := http.CanonicalHeaderKey(k)
		if strings.HasPrefix(ck, s3_constants.AmzUserMetaPrefix) {
			entry.Extended[ck] = []byte(v)
		} else {
			entry.Extended[s3_constants.AmzUserMetaPrefix+ck] = []byte(v)
		}
	}
}

func entryToObjectInfo(key string, entry *filer_pb.Entry) ObjectInfo {
	cc, meta := extractMetadata(entry)
	var mod time.Time
	if entry.Attributes != nil && entry.Attributes.Mtime > 0 {
		mod = time.Unix(entry.Attributes.Mtime, 0).UTC()
	}
	return ObjectInfo{
		Key:          key,
		Size:         int64(filer.FileSize(entry)),
		ETag:         extractETag(entry),
		ContentType:  extractContentType(entry),
		CacheControl: cc,
		Metadata:     meta,
		LastModified: mod,
	}
}

func normalizeETag(e string) string {
	return strings.Trim(strings.TrimSpace(e), `"`)
}

func etagMatchesHeader(currentETag, header string) bool {
	if header == "" {
		return false
	}
	cur := normalizeETag(currentETag)
	for _, part := range strings.Split(header, ",") {
		p := normalizeETag(part)
		if p == "*" || (cur != "" && p == cur) {
			return true
		}
	}
	return false
}

// --- Bucket RPCs ---

func (f *FilerStore) BucketExists(ctx context.Context, bucket string) (bool, error) {
	if err := validateBucketName(bucket); err != nil {
		return false, err
	}
	entry, err := f.lookupEntry(ctx, f.bucketsPath, bucket)
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return entry != nil && entry.IsDirectory, nil
}

func (f *FilerStore) MakeBucket(ctx context.Context, bucket, _ string) error {
	if err := validateBucketName(bucket); err != nil {
		return err
	}
	existing, err := f.lookupEntry(ctx, f.bucketsPath, bucket)
	if err == nil && existing != nil {
		return Errorf(ErrBucketAlreadyOwnedByYou, "bucket %q already exists", bucket)
	}
	if err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return err
	}
	now := time.Now().Unix()
	return f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		return filer_pb.CreateEntry(ctx, client, &filer_pb.CreateEntryRequest{
			Directory: f.bucketsPath,
			Entry: &filer_pb.Entry{
				Name:        bucket,
				IsDirectory: true,
				Attributes: &filer_pb.FuseAttributes{
					Crtime:   now,
					Mtime:    now,
					FileMode: uint32(os.ModeDir | 0755),
				},
			},
		})
	})
}

func (f *FilerStore) ListBuckets(ctx context.Context) ([]BucketInfo, error) {
	var buckets []BucketInfo
	err := filer_pb.ReadDirAllEntries(ctx, f, util.FullPath(f.bucketsPath), "", func(entry *filer_pb.Entry, _ bool) error {
		if !entry.IsDirectory || strings.HasPrefix(entry.Name, ".") {
			return nil
		}
		var created time.Time
		if entry.Attributes != nil && entry.Attributes.Crtime > 0 {
			created = time.Unix(entry.Attributes.Crtime, 0).UTC()
		}
		buckets = append(buckets, BucketInfo{Name: entry.Name, CreationDate: created})
		return nil
	})
	if err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return nil, err
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Name < buckets[j].Name })
	return buckets, nil
}

var errStopWalk = errors.New("stop walk")

func (f *FilerStore) dirHasAnyEntry(ctx context.Context, dir string) (bool, error) {
	var has bool
	err := filer_pb.List(ctx, f, dir, "", func(_ *filer_pb.Entry, _ bool) error {
		has = true
		return nil
	}, "", false, 1)
	if err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return false, err
	}
	return has, nil
}

func (f *FilerStore) bucketHasUserObjects(ctx context.Context, bucket string) (bool, error) {
	var has bool
	bucketRoot := f.bucketDir(bucket)
	var walk func(dir string) error
	walk = func(dir string) error {
		startFrom := ""
		const pageLimit uint32 = 16
		for {
			var count uint32
			var lastName string
			err := filer_pb.List(ctx, f, dir, "", func(entry *filer_pb.Entry, _ bool) error {
				count++
				lastName = entry.Name
				if dir == bucketRoot && (entry.Name == s3_constants.MultipartUploadsFolder || entry.Name == s3_constants.VersionsFolder) {
					return nil
				}
				if !entry.IsDirectory {
					has = true
					return errStopWalk
				}
				return walk(dir + "/" + entry.Name)
			}, startFrom, false, pageLimit)
			if errors.Is(err, errStopWalk) {
				return errStopWalk
			}
			if err != nil {
				return err
			}
			if count < pageLimit || lastName == "" {
				return nil
			}
			startFrom = lastName
		}
	}
	if err := walk(bucketRoot); err != nil && !errors.Is(err, filer_pb.ErrNotFound) && !errors.Is(err, errStopWalk) {
		return false, err
	}
	return has, nil
}

func (f *FilerStore) RemoveBucket(ctx context.Context, bucket string, force bool) error {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return err
	}
	if !force && !f.allowDeleteBucketNotEmpty {
		nonEmpty, err := f.bucketHasUserObjects(ctx, bucket)
		if err != nil {
			return err
		}
		if nonEmpty {
			return Errorf(ErrBucketNotEmpty, "bucket %q is not empty", bucket)
		}
	}
	f.bucketCache.Delete(bucket)
	return filer_pb.Remove(ctx, f, f.bucketsPath, bucket, true, true, true, false, nil)
}

// --- Object Read / Stat ---

func (f *FilerStore) Stat(ctx context.Context, bucket, key string) (ObjectInfo, error) {
	if err := validateBucketName(bucket); err != nil {
		return ObjectInfo{}, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	entry, _, err := f.lookupObjectEntry(ctx, bucket, normKey)
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			if bErr := f.requireBucket(ctx, bucket); bErr != nil {
				return ObjectInfo{}, bErr
			}
			return ObjectInfo{}, Errorf(ErrNoSuchKey, "key %q not found in bucket %q", normKey, bucket)
		}
		return ObjectInfo{}, err
	}
	if entry == nil || (entry.IsDirectory && len(entry.Content) == 0 && len(entry.Chunks) == 0 && (entry.Attributes == nil || entry.Attributes.Mime != s3_constants.FolderMimeType)) {
		return ObjectInfo{}, Errorf(ErrNoSuchKey, "key %q not found in bucket %q", normKey, bucket)
	}
	return entryToObjectInfo(normKey, entry), nil
}

// resolveByteRange computes inclusive [start, end] over an object of totalSize.
func resolveByteRange(opts GetOptions, totalSize int64) (start, end int64, isPartial bool, err error) {
	if !opts.HasRange {
		if totalSize == 0 {
			return 0, -1, false, nil
		}
		return 0, totalSize - 1, false, nil
	}
	if totalSize == 0 {
		return 0, 0, false, Errorf(ErrInvalidRange, "cannot serve range on empty object")
	}
	switch {
	case opts.RangeStart < 0 && opts.RangeEnd > 0:
		// Suffix range: last RangeEnd bytes.
		start = totalSize - opts.RangeEnd
		if start < 0 {
			start = 0
		}
		end = totalSize - 1
	case opts.RangeStart >= 0 && opts.RangeEnd < 0:
		// Open-ended range: RangeStart..EOF.
		if opts.RangeStart >= totalSize {
			return 0, 0, false, Errorf(ErrInvalidRange, "range start %d >= size %d", opts.RangeStart, totalSize)
		}
		start = opts.RangeStart
		end = totalSize - 1
	case opts.RangeStart >= 0 && opts.RangeEnd >= opts.RangeStart:
		if opts.RangeStart >= totalSize {
			return 0, 0, false, Errorf(ErrInvalidRange, "range start %d >= size %d", opts.RangeStart, totalSize)
		}
		start = opts.RangeStart
		end = opts.RangeEnd
		if end >= totalSize {
			end = totalSize - 1
		}
	default:
		return 0, 0, false, Errorf(ErrInvalidRange, "invalid byte range %d-%d", opts.RangeStart, opts.RangeEnd)
	}
	return start, end, true, nil
}

func (f *FilerStore) Get(ctx context.Context, bucket, key string, opts GetOptions) (GetResult, error) {
	if err := validateBucketName(bucket); err != nil {
		return GetResult{}, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return GetResult{}, err
	}
	entry, _, err := f.lookupObjectEntry(ctx, bucket, normKey)
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			if bErr := f.requireBucket(ctx, bucket); bErr != nil {
				return GetResult{}, bErr
			}
			return GetResult{}, Errorf(ErrNoSuchKey, "key %q not found in bucket %q", normKey, bucket)
		}
		return GetResult{}, err
	}
	if entry == nil || (entry.IsDirectory && len(entry.Content) == 0 && len(entry.Chunks) == 0 && (entry.Attributes == nil || entry.Attributes.Mime != s3_constants.FolderMimeType)) {
		return GetResult{}, Errorf(ErrNoSuchKey, "key %q not found in bucket %q", normKey, bucket)
	}

	info := entryToObjectInfo(normKey, entry)
	if opts.IfMatch != "" && !etagMatchesHeader(info.ETag, opts.IfMatch) {
		return GetResult{}, Errorf(ErrPreconditionFailed, "If-Match %q did not match %q", opts.IfMatch, info.ETag)
	}
	if opts.IfNoneMatch != "" && etagMatchesHeader(info.ETag, opts.IfNoneMatch) {
		return GetResult{}, Errorf(ErrNotModified, "If-None-Match %q matched %q", opts.IfNoneMatch, info.ETag)
	}

	totalSize := info.Size
	if opts.HasMaxBytes {
		if opts.MaxBytes < 0 {
			return GetResult{}, Errorf(ErrInvalidArgument, "max_bytes %d must be non-negative", opts.MaxBytes)
		}
		if totalSize > opts.MaxBytes {
			return GetResult{}, Errorf(ErrEntityTooLarge, "object %q size %d exceeds max_bytes %d", normKey, totalSize, opts.MaxBytes)
		}
	}
	if opts.ExactRange && opts.HasRange {
		if opts.RangeStart < 0 || opts.RangeEnd < opts.RangeStart || opts.RangeEnd >= totalSize {
			return GetResult{}, Errorf(ErrInvalidRange, "range %d-%d out of bounds for object size %d", opts.RangeStart, opts.RangeEnd, totalSize)
		}
	}
	start, end, isPartial, err := resolveByteRange(opts, totalSize)
	if err != nil {
		return GetResult{}, err
	}

	var data []byte
	if totalSize > 0 {
		readSize := end - start + 1
		if len(entry.Content) > 0 {
			if end+1 > int64(len(entry.Content)) {
				return GetResult{}, fmt.Errorf("inline content shorter than reported size (%d < %d)", len(entry.Content), end+1)
			}
			data = entry.Content[start : end+1]
		} else if len(entry.Chunks) > 0 {
			var localRead bool
			if len(entry.Chunks) == 1 {
				ch := entry.Chunks[0]
				if ch != nil && !ch.IsChunkManifest && len(ch.CipherKey) == 0 && !ch.IsCompressed && ch.Offset == 0 && int64(ch.Size) >= end+1 {
					if fid := ch.GetFileIdString(); fid != "" {
						if cached, ok := f.chunkCache.Get(fid); ok && int64(len(cached)) >= end+1 {
							data = cached[start : end+1]
							localRead = true
						} else if urls, lerr := f.lookupFileIdFn(ctx, fid); lerr == nil {
							for _, u := range urls {
								if lv := operation.LookupLocalVolume(u); lv != nil {
									if int64(ch.Size) <= chunkCacheMaxSingle {
										if full, handled, rerr := lv.ReadLocalChunk(ctx, fid, 0, int64(ch.Size)); handled {
											if rerr != nil {
												return GetResult{}, rerr
											}
											if int64(len(full)) >= end+1 {
												f.chunkCache.Put(fid, full)
												data = full[start : end+1]
												localRead = true
												break
											}
										}
									} else if b, handled, rerr := lv.ReadLocalChunk(ctx, fid, start, readSize); handled {
										if rerr != nil {
											return GetResult{}, rerr
										}
										data = b
										localRead = true
										break
									}
								}
							}
						}
					}
				}
			}
			if !localRead {
				data, err = f.readChunksRange(ctx, entry.Chunks, totalSize, start, readSize)
				if err != nil {
					return GetResult{}, err
				}
			}
		} else {
			return GetResult{}, fmt.Errorf("data integrity error: entry reports size %d with no content or chunks", totalSize)
		}
	}

	res := GetResult{
		ObjectInfo: info,
		Data:       data,
		IsPartial:  isPartial,
	}
	if isPartial {
		res.ContentRangeStart = start
		res.ContentRangeEnd = end
	}
	return res, nil
}

func (f *FilerStore) readChunksRange(ctx context.Context, chunks []*filer_pb.FileChunk, totalSize, offset, readSize int64) ([]byte, error) {
	visibleIntervals, err := filer.NonOverlappingVisibleIntervals(ctx, f.lookupFileIdFn, chunks, offset, offset+readSize)
	if err != nil {
		return nil, fmt.Errorf("resolve chunks: %w", err)
	}
	chunkViews := filer.ViewFromVisibleIntervals(visibleIntervals, offset, readSize)
	reader := filer.NewChunkReaderAtFromClient(ctx, f.readerCache, chunkViews, totalSize, filer.DefaultPrefetchCount)
	buf := make([]byte, readSize)
	if _, err := io.ReadFull(io.NewSectionReader(reader, offset, readSize), buf); err != nil {
		return nil, fmt.Errorf("read chunked volume data [%d..%d]: %w", offset, offset+readSize-1, err)
	}
	return buf, nil
}

// --- Chunked Volume Write Helpers ---

func (f *FilerStore) assignVolumeFunc(filePath, collection string) func(ctx context.Context, count int, expectedDataSize uint64) (*operation.VolumeAssignRequest, *operation.AssignResult, error) {
	return func(ctx context.Context, count int, expectedDataSize uint64) (*operation.VolumeAssignRequest, *operation.AssignResult, error) {
		var assignResult *filer_pb.AssignVolumeResponse
		err := f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
			resp, err := client.AssignVolume(ctx, &filer_pb.AssignVolumeRequest{
				Count:            int32(count),
				Collection:       collection,
				DataCenter:       f.dataCenter,
				Path:             filePath,
				ExpectedDataSize: expectedDataSize,
			})
			if err != nil {
				return fmt.Errorf("assign volume: %w", err)
			}
			if resp.Error != "" {
				return fmt.Errorf("assign volume: %s", resp.Error)
			}
			if resp.Location == nil {
				return fmt.Errorf("assign volume: empty location for %s", resp.FileId)
			}
			assignResult = resp
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		granted := uint64(assignResult.Count)
		if granted == 0 {
			granted = 1
		}
		return nil, &operation.AssignResult{
			Fid:       assignResult.FileId,
			Url:       assignResult.Location.Url,
			PublicUrl: assignResult.Location.PublicUrl,
			Count:     granted,
			Auth:      security.EncodedJwt(assignResult.Auth),
		}, nil
	}
}

func (f *FilerStore) assignSingleFid(ctx context.Context, filePath, collection string, expectedDataSize uint64) (*operation.AssignResult, bool, error) {
	// Only batch FIDs on the live production path (no test hooks) so mock
	// tests asserting exact AssignVolume call counts remain unaffected.
	if f.withFilerClientFn != nil || f.uploadFunc != nil {
		_, res, err := f.assignVolumeFunc(filePath, collection)(ctx, 1, expectedDataSize)
		return res, false, err
	}

	now := time.Now()
	f.fidBatchMu.Lock()
	if b := f.fidBatches[collection]; b != nil && b.remaining > 0 && now.Before(b.expiresAt) {
		key := b.nextKey
		b.nextKey++
		b.remaining--
		vid, url, pubUrl := b.vid, b.url, b.publicUrl
		f.fidBatchMu.Unlock()
		return &operation.AssignResult{
			Fid:       needle.NewFileId(vid, uint64(key), rand.Uint32()).String(),
			Url:       url,
			PublicUrl: pubUrl,
			Count:     1,
		}, true, nil
	}
	f.fidBatchMu.Unlock()

	perFile := expectedDataSize
	if perFile < 4096 {
		perFile = 4096
	}
	batchCount := int((16 << 20) / perFile)
	if batchCount > 64 {
		batchCount = 64
	}
	if batchCount < 1 {
		batchCount = 1
	}

	_, res, err := f.assignVolumeFunc(filePath, collection)(ctx, batchCount, expectedDataSize)
	if err != nil {
		return nil, false, err
	}
	if res.Auth != "" || res.Count <= 1 {
		return res, false, nil
	}
	fidObj, parseErr := needle.ParseFileIdFromString(res.Fid)
	if parseErr != nil {
		return res, false, nil
	}

	// Keep the first FID for this caller and stash the remaining granted-1.
	f.fidBatchMu.Lock()
	if f.fidBatches == nil {
		f.fidBatches = make(map[string]*fidBatch)
	}
	f.fidBatches[collection] = &fidBatch{
		vid:       fidObj.VolumeId,
		nextKey:   fidObj.Key + 1,
		remaining: res.Count - 1,
		url:       res.Url,
		publicUrl: res.PublicUrl,
		expiresAt: time.Now().Add(5 * time.Second),
	}
	f.fidBatchMu.Unlock()
	return res, false, nil
}

func (f *FilerStore) invalidateFidBatch(collection string) {
	f.fidBatchMu.Lock()
	delete(f.fidBatches, collection)
	f.fidBatchMu.Unlock()
}

func (f *FilerStore) uploadBytesToVolumes(ctx context.Context, filePath, bucket, mimeType string, data []byte, allowInline bool) (*operation.ChunkedUploadResult, [16]byte, error) {
	sum := md5.Sum(data)
	collection := f.collectionName(bucket)
	saveInline := allowInline && f.saveSmallInline && f.smallFileLimit > 0

	// Fast single-chunk path (covers empty, inline <=4 KiB, 64 KiB, 4 MiB, up
	// to chunkSize 8 MiB): computes MD5 once, avoids intermediate bytes.Buffer
	// copy and goroutine spawn, and writes directly to a colocated local volume.
	if int64(len(data)) <= int64(f.chunkSize) {
		if len(data) == 0 {
			return &operation.ChunkedUploadResult{TotalSize: 0}, sum, nil
		}
		if saveInline && int64(len(data)) <= f.smallFileLimit {
			return &operation.ChunkedUploadResult{
				TotalSize:    int64(len(data)),
				SmallContent: data,
			}, sum, nil
		}

		md5B64 := base64.StdEncoding.EncodeToString(sum[:])
		assignResult, fromBatch, err := f.assignSingleFid(ctx, filePath, collection, uint64(len(data)))
		if err != nil {
			return nil, sum, fmt.Errorf("assign volume: %w", err)
		}

		uploadOnce := func(ctx context.Context, ar *operation.AssignResult) (*operation.UploadResult, error) {
			if f.uploadFunc == nil && !f.cipher {
				if lv := operation.LookupLocalVolume(ar.Url); lv != nil {
					if localRes, handled, localErr := lv.WriteLocalChunk(ctx, ar.Fid, data, mimeType, md5B64, ar.Auth); handled {
						return localRes, localErr
					}
				}
			}
			uploadOpt := &operation.UploadOption{
				UploadUrl: fmt.Sprintf("http://%s/%s", ar.Url, ar.Fid),
				Cipher:    f.cipher,
				MimeType:  mimeType,
				Jwt:       ar.Auth,
				Md5:       md5B64,
			}
			if f.uploadFunc != nil {
				return f.uploadFunc(ctx, data, uploadOpt)
			}
			uploader, uerr := operation.NewUploader()
			if uerr != nil {
				return nil, fmt.Errorf("create uploader: %w", uerr)
			}
			return uploader.UploadData(ctx, data, uploadOpt)
		}

		// The first assignment is the one in hand; any further one is fresh from
		// the master, as the cached batch names the volume that just refused.
		next := assignResult
		assign := func(ctx context.Context) (*operation.AssignResult, error) {
			if ar := next; ar != nil {
				next = nil
				return ar, nil
			}
			f.invalidateFidBatch(collection)
			_, fresh, err := f.assignVolumeFunc(filePath, collection)(ctx, 1, uint64(len(data)))
			return fresh, err
		}
		assignResult, uploadResult, upErr := operation.UploadToVolume(ctx, len(data), assign, uploadOnce)
		if upErr != nil && fromBatch {
			// whatever the cached volume said, a fresh assignment is owed
			assignResult, uploadResult, upErr = operation.UploadToVolume(ctx, len(data), assign, uploadOnce)
		}
		if upErr != nil {
			return nil, sum, fmt.Errorf("upload chunk: %w", upErr)
		}
		fc := uploadResult.ToPbFileChunk(assignResult.Fid, 0, time.Now().UnixNano())
		if fc.ETag == "" {
			fc.ETag = md5B64
		}
		return &operation.ChunkedUploadResult{
			FileChunks:        []*filer_pb.FileChunk{fc},
			TotalSize:         int64(len(data)),
			SingleChunkMd5:    sum,
			HasSingleChunkMd5: true,
		}, sum, nil
	}

	chunkResult, err := operation.UploadReaderInChunks(ctx, bytes.NewReader(data), &operation.ChunkedUploadOption{
		ChunkSize:       f.chunkSize,
		SmallFileLimit:  f.smallFileLimit,
		ExpectedSize:    int64(len(data)),
		SkipStreamMd5:   true,
		Collection:      collection,
		DataCenter:      f.dataCenter,
		SaveSmallInline: saveInline,
		MimeType:        mimeType,
		Cipher:          f.cipher,
		AssignFunc:      f.assignVolumeFunc(filePath, collection),
		UploadFunc:      f.uploadFunc,
	})
	if err != nil {
		if chunkResult != nil && len(chunkResult.FileChunks) > 0 {
			f.deleteOrphanedChunks(chunkResult.FileChunks)
		}
		return nil, sum, err
	}
	return chunkResult, sum, nil
}

func (f *FilerStore) deleteOrphanedChunks(chunks []*filer_pb.FileChunk) {
	if len(chunks) == 0 {
		return
	}
	fileIds := make([]string, 0, len(chunks))
	for _, c := range chunks {
		if fid := c.GetFileIdString(); fid != "" {
			fileIds = append(fileIds, fid)
		}
	}
	if len(fileIds) == 0 {
		return
	}
	resultsMap := make(map[string]*operation.LookupResult)
	lookupFunc := func(vids []string) (map[string]*operation.LookupResult, error) {
		results := make(map[string]*operation.LookupResult)
		err := f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
			resp, err := client.LookupVolume(context.Background(), &filer_pb.LookupVolumeRequest{VolumeIds: vids})
			if err != nil {
				return err
			}
			for vid, locs := range resp.LocationsMap {
				r := &operation.LookupResult{VolumeOrFileId: vid}
				for _, loc := range locs.Locations {
					r.Locations = append(r.Locations, operation.Location{
						Url:        loc.Url,
						PublicUrl:  loc.PublicUrl,
						DataCenter: loc.DataCenter,
						GrpcPort:   int(loc.GrpcPort),
					})
				}
				results[vid] = r
				resultsMap[vid] = r
			}
			return nil
		})
		return results, err
	}
	for _, res := range operation.DeleteFileIdsWithLookupVolumeId(f.dialOption, fileIds, lookupFunc) {
		if res.Error == "" {
			continue
		}
		// Fallback to HTTP DELETE on the volume URL if the volume ZAP/gRPC
		// BatchDelete port is unavailable (e.g. HTTP-only volume servers).
		if vid, _, parseErr := operation.ParseFileId(res.FileId); parseErr == nil {
			if lr := resultsMap[vid]; lr != nil && len(lr.Locations) > 0 {
				u := lr.Locations[0].Url
				if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
					u = "http://" + u
				}
				if req, reqErr := http.NewRequest(http.MethodDelete, strings.TrimRight(u, "/")+"/"+res.FileId, nil); reqErr == nil {
					if resp, doErr := util_http.GetGlobalHttpClient().Do(req); doErr == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
						if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
							continue
						}
					}
				}
			}
		}
		glog.Warningf("object.FilerStore: failed to cleanup orphaned chunk %s: %s", res.FileId, res.Error)
	}
}

func (f *FilerStore) checkWritePreconditions(ctx context.Context, bucket, normKey string, opts PutOptions) error {
	if opts.IfMatch == "" && opts.IfNoneMatch == "" {
		return nil
	}
	existing, fromOwner, err := f.lookupObjectEntry(ctx, bucket, normKey)
	exists := err == nil && existing != nil && !existing.IsDirectory
	if err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return err
	}
	// In a multi-filer cluster, never reject a conditional write based on a
	// non-owner replica (e.g., if the ring has not yet arrived or the owner was
	// transiently skipped). Let the server-side ObjectTransaction decide
	// atomically on the authoritative LockRing owner.
	if !fromOwner && f.hasMultipleFilers() {
		return nil
	}
	if opts.IfNoneMatch != "" {
		if normalizeETag(opts.IfNoneMatch) == "*" {
			if exists {
				return Errorf(ErrPreconditionFailed, "If-None-Match: * failed (key %q already exists)", normKey)
			}
		} else if exists && etagMatchesHeader(extractETag(existing), opts.IfNoneMatch) {
			return Errorf(ErrPreconditionFailed, "If-None-Match %q matched existing object", opts.IfNoneMatch)
		}
	}
	if opts.IfMatch != "" {
		if !exists {
			return Errorf(ErrPreconditionFailed, "If-Match %q failed (key %q does not exist)", opts.IfMatch, normKey)
		}
		curETag := extractETag(existing)
		if !etagMatchesHeader(curETag, opts.IfMatch) {
			return Errorf(ErrPreconditionFailed, "If-Match %q did not match current ETag %q", opts.IfMatch, curETag)
		}
	}
	return nil
}

func parseETagList(header string) []string {
	var out []string
	for _, part := range strings.Split(header, ",") {
		if p := normalizeETag(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func buildPutWriteCondition(opts PutOptions) (*filer_pb.WriteCondition, bool) {
	if opts.IfMatch == "" && opts.IfNoneMatch == "" {
		return nil, false
	}
	var clauses []*filer_pb.WriteCondition_Clause
	ifNotExists := false
	if opts.IfNoneMatch != "" {
		if normalizeETag(opts.IfNoneMatch) == "*" {
			ifNotExists = true
			clauses = append(clauses, &filer_pb.WriteCondition_Clause{
				Kind: filer_pb.WriteCondition_IF_NOT_EXISTS,
			})
		} else if etags := parseETagList(opts.IfNoneMatch); len(etags) > 0 {
			clauses = append(clauses, &filer_pb.WriteCondition_Clause{
				Kind:  filer_pb.WriteCondition_IF_ETAG_NOT_MATCH,
				Etags: etags,
			})
		}
	}
	if opts.IfMatch != "" {
		if normalizeETag(opts.IfMatch) == "*" {
			clauses = append(clauses, &filer_pb.WriteCondition_Clause{
				Kind: filer_pb.WriteCondition_IF_EXISTS,
			})
		} else if etags := parseETagList(opts.IfMatch); len(etags) > 0 {
			clauses = append(clauses, &filer_pb.WriteCondition_Clause{
				Kind:  filer_pb.WriteCondition_IF_ETAG_MATCH,
				Etags: etags,
			})
		}
	}
	if len(clauses) == 0 {
		return nil, false
	}
	return &filer_pb.WriteCondition{Clauses: clauses}, ifNotExists
}

func (f *FilerStore) execObjectTransaction(ctx context.Context, preferred pb.ServerAddress, normKey string, req *filer_pb.ObjectTransactionRequest) error {
	return f.withFilerClientFailoverTrack(preferred, false, nil, func(client filer_pb.HanzoFilerClient) error {
		return applyObjectTransaction(ctx, client, normKey, req)
	})
}

func applyObjectTransaction(ctx context.Context, client filer_pb.HanzoFilerClient, normKey string, req *filer_pb.ObjectTransactionRequest) error {
	resp, txErr := client.ObjectTransaction(ctx, req)
	if txErr != nil {
		return txErr
	}
	if resp == nil {
		return fmt.Errorf("ObjectTransaction %s: %w: missing acknowledgement", req.LockKey, errObjectTxnApplication)
	}
	if resp.ErrorCode == filer_pb.FilerError_PRECONDITION_FAILED {
		return Errorf(ErrPreconditionFailed, "conditional put precondition failed for %q", normKey)
	}
	if resp.ErrorCode != filer_pb.FilerError_OK {
		if sentinel := filer_pb.FilerErrorToSentinel(resp.ErrorCode); sentinel != nil {
			return fmt.Errorf("ObjectTransaction %s: %w", req.LockKey, sentinel)
		}
		return fmt.Errorf("ObjectTransaction %s: %w: %s", req.LockKey, errObjectTxnApplication, resp.Error)
	}
	if resp.Error != "" {
		return fmt.Errorf("ObjectTransaction %s: %w: %s", req.LockKey, errObjectTxnApplication, resp.Error)
	}
	return nil
}

// --- Put / Delete ---

func (f *FilerStore) Put(ctx context.Context, bucket, key string, data []byte, opts PutOptions) (PutResult, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return PutResult{}, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return PutResult{}, err
	}
	writeCond, ifNotExists := buildPutWriteCondition(opts)
	conditional := writeCond != nil
	willUploadChunks := len(data) > 0 && !(f.saveSmallInline && f.smallFileLimit > 0 && int64(len(data)) <= f.smallFileLimit)
	var keyMu *sync.Mutex
	if conditional {
		// Pre-check only when we would otherwise upload volume chunks, avoiding
		// orphaned chunks on doomed writes while skipping an unnecessary extra
		// round-trip for inline objects (<= SmallFileLimit). Authoritative
		// multi-pod atomicity is enforced server-side via ObjectTransaction below.
		keyMu = f.keyLock(bucket, normKey)
		keyMu.Lock()
		defer keyMu.Unlock()
		if willUploadChunks {
			if err := f.checkWritePreconditions(ctx, bucket, normKey, opts); err != nil {
				return PutResult{}, err
			}
		}
	}

	mimeType := opts.ContentType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	filePath := f.objectFullPath(bucket, normKey)

	chunkResult, md5Sum, err := f.uploadBytesToVolumes(ctx, filePath, bucket, mimeType, data, true)
	if err != nil {
		return PutResult{}, fmt.Errorf("chunked volume upload: %w", err)
	}

	etag := hex.EncodeToString(md5Sum[:])
	now := time.Now().UTC()
	dir, name := f.objectDirAndName(bucket, normKey)

	entry := &filer_pb.Entry{
		Name:        name,
		IsDirectory: false,
		Attributes: &filer_pb.FuseAttributes{
			Crtime:   now.Unix(),
			Mtime:    now.Unix(),
			FileMode: f.defaultFileMode,
			Mime:     mimeType,
			FileSize: uint64(chunkResult.TotalSize),
			Md5:      md5Sum[:],
		},
		Chunks:   chunkResult.FileChunks,
		Content:  chunkResult.SmallContent,
		Extended: map[string][]byte{s3_constants.ExtETagKey: []byte(etag)},
	}
	applyPutMetadata(entry, opts)

	if !conditional {
		keyMu = f.keyLock(bucket, normKey)
		keyMu.Lock()
		defer keyMu.Unlock()
	}

	owner := f.routableWriteOwner(bucket, normKey)
	preferred := f.preferredOwnerForKey(bucket, normKey)
	if conditional || owner != "" || f.hasMultipleFilers() {
		err = f.execObjectTransaction(ctx, preferred, normKey, &filer_pb.ObjectTransactionRequest{
			LockKey:   filePath,
			RouteKey:  f.objectRouteKey(bucket, normKey),
			Condition: writeCond,
			Mutations: []*filer_pb.ObjectMutation{{
				Type:      filer_pb.ObjectMutation_PUT,
				Directory: dir,
				Entry:     entry,
			}},
		})
	} else {
		err = f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
			return filer_pb.CreateEntry(ctx, client, &filer_pb.CreateEntryRequest{
				Directory: dir,
				Entry:     entry,
				OExcl:     ifNotExists,
				Condition: writeCond,
			})
		})
	}
	if err != nil {
		f.deleteOrphanedChunks(chunkResult.FileChunks)
		if errors.Is(err, filer_pb.ErrPreconditionFailed) || errors.Is(err, filer_pb.ErrEntryAlreadyExists) {
			return PutResult{}, Errorf(ErrPreconditionFailed, "conditional put precondition failed for %q", normKey)
		}
		return PutResult{}, err
	}

	return PutResult{
		ETag:         etag,
		Size:         chunkResult.TotalSize,
		LastModified: now,
	}, nil
}

func (f *FilerStore) Delete(ctx context.Context, bucket, key string) (bool, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return false, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return false, err
	}
	dir, name := f.objectDirAndName(bucket, normKey)
	keyMu := f.keyLock(bucket, normKey)
	keyMu.Lock()
	defer keyMu.Unlock()

	existing, _, err := f.lookupObjectEntry(ctx, bucket, normKey)
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if existing == nil {
		return false, nil
	}
	owner := f.routableWriteOwner(bucket, normKey)
	preferred := f.preferredOwnerForKey(bucket, normKey)
	if owner != "" || f.hasMultipleFilers() {
		filePath := f.objectFullPath(bucket, normKey)
		err = f.execObjectTransaction(ctx, preferred, normKey, &filer_pb.ObjectTransactionRequest{
			LockKey:  filePath,
			RouteKey: f.objectRouteKey(bucket, normKey),
			Mutations: []*filer_pb.ObjectMutation{{
				Type:         filer_pb.ObjectMutation_DELETE,
				Directory:    dir,
				Name:         name,
				IsDeleteData: true,
			}},
		})
	} else {
		err = filer_pb.Remove(ctx, f, dir, name, true, false, false, false, nil)
	}
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	f.cleanupEmptyParentDirs(ctx, bucket, dir, f.filerClientForKey(bucket, normKey))
	return true, nil
}

func (f *FilerStore) cleanupEmptyParentDirs(ctx context.Context, bucket, dir string, fc filer_pb.FilerClient) {
	bucketRoot := f.bucketDir(bucket)
	for cur := dir; cur != bucketRoot && strings.HasPrefix(cur, bucketRoot+"/"); cur = path.Dir(cur) {
		var hasEntries bool
		err := filer_pb.List(ctx, fc, cur, "", func(_ *filer_pb.Entry, _ bool) error {
			hasEntries = true
			return nil
		}, "", false, 1)
		if (err != nil && !errors.Is(err, filer_pb.ErrNotFound)) || hasEntries {
			return
		}
		if err := filer_pb.Remove(ctx, fc, path.Dir(cur), path.Base(cur), false, false, false, false, nil); err != nil {
			return
		}
	}
}

// --- ListObjects ---

type listItem struct {
	key      string
	isPrefix bool
	info     ObjectInfo
}

// safeMarkerSeekSegment returns the largest prefix of marker's first path
// segment that can safely be passed as ListEntries.StartFromFileName (with
// inclusive=true) without skipping any directory whose descendants sort after
// marker in ASCII byte order (where '-' (45) and '.' (46) precede '/' (47)).
func safeMarkerSeekSegment(markerRem string) string {
	seg := markerRem
	if slash := strings.IndexByte(seg, '/'); slash >= 0 {
		seg = seg[:slash]
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] < '/' {
			return seg[:i]
		}
	}
	return seg
}

func (f *FilerStore) List(ctx context.Context, bucket string, opts ListOptions) (ListResult, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return ListResult{}, err
	}
	maxKeys := int(opts.MaxKeys)
	if maxKeys <= 0 {
		maxKeys = defaultMaxKeys
	}
	prefix := strings.TrimPrefix(opts.Prefix, "/")
	delimiter := opts.Delimiter
	marker := opts.Marker

	bucketRoot := f.bucketDir(bucket)
	// Keep at most maxKeys+1 smallest distinct keys > marker in sorted order so
	// traversal can prune subtrees and stop streaming as soon as entries exceed
	// the cutoff, turning pagination from O(N^2) full-bucket scans into O(page).
	items := make([]listItem, 0, maxKeys+1)
	seenPrefixes := make(map[string]struct{})
	canCutoff := delimiter == "" || delimiter == "/"

	cutoff := func() (string, bool) {
		if len(items) > maxKeys {
			return items[maxKeys].key, true
		}
		return "", false
	}

	addItem := func(it listItem) {
		if it.key <= marker {
			return
		}
		if c, ok := cutoff(); ok && it.key >= c {
			return
		}
		if it.isPrefix {
			if _, dup := seenPrefixes[it.key]; dup {
				return
			}
			seenPrefixes[it.key] = struct{}{}
		}
		idx := sort.Search(len(items), func(i int) bool { return items[i].key >= it.key })
		if idx < len(items) && items[idx].key == it.key {
			return
		}
		if len(items) < maxKeys+1 {
			items = append(items, listItem{})
			copy(items[idx+1:], items[idx:])
			items[idx] = it
		} else {
			copy(items[idx+1:], items[idx:maxKeys])
			items[idx] = it
		}
	}

	addPrefix := func(cp string) {
		addItem(listItem{key: cp, isPrefix: true})
	}

	pageLimit := uint32(maxKeys + 4)
	if pageLimit > 1004 {
		pageLimit = 1004
	}

	var walk func(relDir, namePrefix string) error
	walk = func(relDir, namePrefix string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fullDir := bucketRoot
		if relDir != "" {
			fullDir += "/" + relDir
		}

		// Compute safe marker-seek start for this directory.
		startFrom := ""
		inclusive := false
		if marker != "" {
			if relDir == "" {
				seek := safeMarkerSeekSegment(marker)
				if seek > namePrefix {
					startFrom = seek
					inclusive = true
				}
			} else {
				dirPrefix := relDir + "/"
				if strings.HasPrefix(marker, dirPrefix) {
					seek := safeMarkerSeekSegment(marker[len(dirPrefix):])
					if seek > namePrefix {
						startFrom = seek
						inclusive = true
					}
				} else if marker > dirPrefix {
					// Every descendant under relDir/ sorts strictly before marker.
					return nil
				}
			}
		}

		var snapshotTsNs int64
		for {
			var count uint32
			var lastName string
			stopped := false
			err := f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
				var listErr error
				snapshotTsNs, listErr = filer_pb.DoHanzoListWithSnapshot(
					ctx, client, util.FullPath(fullDir), namePrefix,
					func(entry *filer_pb.Entry, _ bool) error {
						count++
						lastName = entry.Name
						// Skip internal S3 metadata folders at bucket root.
						if relDir == "" && (entry.Name == s3_constants.MultipartUploadsFolder || entry.Name == s3_constants.VersionsFolder) {
							return nil
						}
						relPath := entry.Name
						if relDir != "" {
							relPath = relDir + "/" + entry.Name
						}

						if canCutoff {
							if c, ok := cutoff(); ok && relPath >= c {
								stopped = true
								return errStopWalk
							}
						}

						if entry.IsDirectory {
							dirKey := relPath + "/"
							// Check whether this directory can possibly match prefix.
							if prefix != "" && !strings.HasPrefix(dirKey, prefix) && !strings.HasPrefix(prefix, dirKey) {
								return nil
							}
							// If this directory is an explicit directory object marker, include it.
							if entry.Attributes != nil && entry.Attributes.Mime == s3_constants.FolderMimeType && strings.HasPrefix(dirKey, prefix) {
								if delimiter != "" {
									rest := dirKey[len(prefix):]
									if idx := strings.Index(rest, delimiter); idx >= 0 {
										addPrefix(prefix + rest[:idx+len(delimiter)])
									} else {
										addItem(listItem{key: dirKey, info: entryToObjectInfo(dirKey, entry)})
									}
								} else {
									addItem(listItem{key: dirKey, info: entryToObjectInfo(dirKey, entry)})
								}
							}
							// Skip subtree completely if every descendant sorts before marker.
							if marker != "" && marker >= dirKey && !strings.HasPrefix(marker, dirKey) {
								return nil
							}
							if canCutoff {
								if c, ok := cutoff(); ok && dirKey >= c {
									return nil
								}
							}
							// When delimiter == "/" and dirKey already contains a delimiter past prefix,
							// fold the entire subtree into one CommonPrefix with a single limit=1 probe.
							if delimiter == "/" && strings.HasPrefix(dirKey, prefix) {
								rest := dirKey[len(prefix):]
								if idx := strings.Index(rest, delimiter); idx >= 0 {
									cp := prefix + rest[:idx+len(delimiter)]
									if cp <= marker {
										return nil
									}
									if _, dup := seenPrefixes[cp]; dup {
										return nil
									}
									if c, ok := cutoff(); ok && cp >= c {
										return nil
									}
									nonEmpty, probeErr := f.dirHasAnyEntry(ctx, bucketRoot+"/"+relPath)
									if probeErr != nil {
										return probeErr
									}
									if nonEmpty {
										addPrefix(cp)
									}
									return nil
								}
							}
							return walk(relPath, "")
						}

						// Regular file entry.
						if !strings.HasPrefix(relPath, prefix) {
							return nil
						}
						if delimiter != "" {
							rest := relPath[len(prefix):]
							if idx := strings.Index(rest, delimiter); idx >= 0 {
								addPrefix(prefix + rest[:idx+len(delimiter)])
								return nil
							}
						}
						addItem(listItem{key: relPath, info: entryToObjectInfo(relPath, entry)})
						return nil
					},
					startFrom, inclusive, pageLimit, snapshotTsNs,
				)
				return listErr
			})
			if errors.Is(err, errStopWalk) || stopped {
				return nil
			}
			if err != nil {
				return err
			}
			if count < pageLimit || lastName == "" {
				return nil
			}
			startFrom = lastName
			inclusive = false
		}
	}

	// Jump straight to the static directory prefix of opts.Prefix so the filer
	// DB iterator seeks directly to matching keys instead of scanning the entire
	// bucket root.
	startDir := ""
	firstNamePrefix := prefix
	if slash := strings.LastIndexByte(prefix, '/'); slash >= 0 {
		startDir = prefix[:slash]
		firstNamePrefix = prefix[slash+1:]
		// If prefix ends with "/" (e.g. "a/b/"), check if startDir itself is an
		// explicit directory object marker so it is included just like a root walk.
		if firstNamePrefix == "" {
			dirKey := startDir + "/"
			if dirKey > marker {
				parentDir, dirName := f.objectDirAndName(bucket, startDir)
				if dirEntry, derr := f.lookupEntry(ctx, parentDir, dirName); derr == nil && dirEntry != nil && dirEntry.IsDirectory && dirEntry.Attributes != nil && dirEntry.Attributes.Mime == s3_constants.FolderMimeType {
					addItem(listItem{key: dirKey, info: entryToObjectInfo(dirKey, dirEntry)})
				}
			}
		}
	}

	if err := walk(startDir, firstNamePrefix); err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return ListResult{}, err
	}

	res := ListResult{}
	if len(items) > maxKeys {
		res.IsTruncated = true
		items = items[:maxKeys]
		res.NextMarker = items[len(items)-1].key
	}
	for _, it := range items {
		if it.isPrefix {
			res.CommonPrefixes = append(res.CommonPrefixes, it.key)
		} else {
			res.Objects = append(res.Objects, it.info)
		}
	}
	return res, nil
}

// --- Multipart Uploads (exact .uploads/<sha1(key)>_<uuid>/ layout matching s3api) ---

func generateMultipartUploadID(normKey string) string {
	h := sha1.Sum([]byte(normKey))
	return fmt.Sprintf("%x_%s", h, strings.ReplaceAll(uuid.New().String(), "-", ""))
}

func validateUploadIDForKey(normKey, uploadID string) bool {
	if uploadID == "" || strings.ContainsAny(uploadID, "/\\") {
		return false
	}
	h := fmt.Sprintf("%x", sha1.Sum([]byte(normKey)))
	if uploadID == h {
		return true
	}
	if len(uploadID) == len(h)+1+32 && strings.HasPrefix(uploadID, h+"_") {
		for _, r := range uploadID[len(h)+1:] {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
				return false
			}
		}
		return true
	}
	return false
}

func parseMultipartPartNumber(name string) (uint32, error) {
	if !strings.HasSuffix(name, multipartPartExt) {
		return 0, fmt.Errorf("not a part file")
	}
	base := strings.TrimSuffix(name, multipartPartExt)
	if idx := strings.IndexByte(base, '_'); idx > 0 {
		base = base[:idx]
	}
	n, err := strconv.ParseUint(base, 10, 32)
	if err != nil || n == 0 || n > maxMultipartPartNo {
		return 0, fmt.Errorf("invalid part number in %q", name)
	}
	return uint32(n), nil
}

func latestChunkModifiedNs(entry *filer_pb.Entry) int64 {
	var best int64
	for _, c := range entry.GetChunks() {
		if c.ModifiedTsNs > best {
			best = c.ModifiedTsNs
		}
	}
	if best == 0 && entry.Attributes != nil {
		best = entry.Attributes.Mtime * int64(time.Second)
	}
	return best
}

func (f *FilerStore) CreateMultipartUpload(ctx context.Context, bucket, key string, opts PutOptions) (string, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return "", err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return "", err
	}
	uploadID := generateMultipartUploadID(normKey)
	now := time.Now().Unix()
	mimeType := opts.ContentType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	entry := &filer_pb.Entry{
		Name:        uploadID,
		IsDirectory: true,
		Attributes: &filer_pb.FuseAttributes{
			Crtime:   now,
			Mtime:    now,
			FileMode: uint32(os.ModeDir | 0755),
			Mime:     mimeType,
		},
		Extended: map[string][]byte{
			s3_constants.ExtMultipartObjectKey: []byte(normKey),
		},
	}
	applyPutMetadata(entry, opts)

	err = f.filerClientForKey(bucket, normKey).WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		return filer_pb.CreateEntry(ctx, client, &filer_pb.CreateEntryRequest{
			Directory: f.uploadsDir(bucket),
			Entry:     entry,
		})
	})
	if err != nil {
		return "", err
	}
	return uploadID, nil
}

func (f *FilerStore) lookupUploadEntry(ctx context.Context, bucket, normKey, uploadID string) (*filer_pb.Entry, error) {
	if !validateUploadIDForKey(normKey, uploadID) {
		return nil, Errorf(ErrNoSuchUpload, "upload %q does not match key %q", uploadID, normKey)
	}
	var entry *filer_pb.Entry
	err := f.filerClientForKey(bucket, normKey).WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		resp, lookupErr := filer_pb.LookupEntry(ctx, client, &filer_pb.LookupDirectoryEntryRequest{
			Directory: f.uploadsDir(bucket),
			Name:      uploadID,
		})
		if lookupErr != nil {
			return lookupErr
		}
		entry = resp.Entry
		return nil
	})
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return nil, Errorf(ErrNoSuchUpload, "upload %q not found", uploadID)
		}
		return nil, err
	}
	if entry == nil || !entry.IsDirectory {
		return nil, Errorf(ErrNoSuchUpload, "upload %q not found", uploadID)
	}
	if storedKey := entry.Extended[s3_constants.ExtMultipartObjectKey]; len(storedKey) > 0 && string(storedKey) != normKey {
		return nil, Errorf(ErrNoSuchUpload, "upload %q does not match key %q", uploadID, normKey)
	}
	return entry, nil
}

func (f *FilerStore) UploadPart(ctx context.Context, bucket, key, uploadID string, partNumber uint32, data []byte) (PartInfo, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return PartInfo{}, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return PartInfo{}, err
	}
	if partNumber == 0 || partNumber > maxMultipartPartNo {
		return PartInfo{}, Errorf(ErrInvalidArgument, "partNumber %d out of range [1..%d]", partNumber, maxMultipartPartNo)
	}
	if _, err := f.lookupUploadEntry(ctx, bucket, normKey, uploadID); err != nil {
		return PartInfo{}, err
	}

	uploadDir := f.uploadsDir(bucket) + "/" + uploadID
	partName := fmt.Sprintf("%04d_%s%s", partNumber, uuid.NewString(), multipartPartExt)
	partPath := uploadDir + "/" + partName

	// Multipart parts ALWAYS upload to volume chunks (SaveSmallInline = false) so
	// CompleteMultipartUpload can stitch FileChunks zero-copy.
	chunkResult, md5Sum, err := f.uploadBytesToVolumes(ctx, partPath, bucket, "application/octet-stream", data, false)
	if err != nil {
		return PartInfo{}, fmt.Errorf("upload part %d: %w", partNumber, err)
	}
	etag := hex.EncodeToString(md5Sum[:])
	now := time.Now().UTC()

	partEntry := &filer_pb.Entry{
		Name:        partName,
		IsDirectory: false,
		Attributes: &filer_pb.FuseAttributes{
			Crtime:   now.Unix(),
			Mtime:    now.Unix(),
			FileMode: f.defaultFileMode,
			FileSize: uint64(chunkResult.TotalSize),
			Md5:      md5Sum[:],
		},
		Chunks:   chunkResult.FileChunks,
		Extended: map[string][]byte{s3_constants.ExtETagKey: []byte(etag)},
	}
	err = f.filerClientForKey(bucket, normKey).WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		return filer_pb.CreateEntry(ctx, client, &filer_pb.CreateEntryRequest{
			Directory: uploadDir,
			Entry:     partEntry,
		})
	})
	if err != nil {
		f.deleteOrphanedChunks(chunkResult.FileChunks)
		return PartInfo{}, err
	}

	return PartInfo{
		PartNumber:   partNumber,
		ETag:         etag,
		Size:         chunkResult.TotalSize,
		LastModified: now,
	}, nil
}

func (f *FilerStore) ListParts(ctx context.Context, bucket, key, uploadID string, marker, maxParts uint32) (ListPartsResult, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return ListPartsResult{}, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return ListPartsResult{}, err
	}
	if _, err := f.lookupUploadEntry(ctx, bucket, normKey, uploadID); err != nil {
		return ListPartsResult{}, err
	}
	limit := int(maxParts)
	if limit <= 0 {
		limit = defaultMaxParts
	}

	uploadDir := f.uploadsDir(bucket) + "/" + uploadID
	latestByPart := make(map[uint32]*filer_pb.Entry)
	err = filer_pb.ReadDirAllEntries(ctx, f.filerClientForKey(bucket, normKey), util.FullPath(uploadDir), "", func(entry *filer_pb.Entry, _ bool) error {
		if entry.IsDirectory {
			return nil
		}
		pn, parseErr := parseMultipartPartNumber(entry.Name)
		if parseErr != nil {
			return nil
		}
		if prev, ok := latestByPart[pn]; !ok || latestChunkModifiedNs(entry) >= latestChunkModifiedNs(prev) {
			latestByPart[pn] = entry
		}
		return nil
	})
	if err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return ListPartsResult{}, err
	}

	partNos := make([]uint32, 0, len(latestByPart))
	for pn := range latestByPart {
		if pn > marker {
			partNos = append(partNos, pn)
		}
	}
	sort.Slice(partNos, func(i, j int) bool { return partNos[i] < partNos[j] })

	res := ListPartsResult{}
	if len(partNos) > limit {
		res.IsTruncated = true
		partNos = partNos[:limit]
		res.NextPartNumberMarker = partNos[len(partNos)-1]
	}
	for _, pn := range partNos {
		e := latestByPart[pn]
		var mod time.Time
		if e.Attributes != nil && e.Attributes.Mtime > 0 {
			mod = time.Unix(e.Attributes.Mtime, 0).UTC()
		}
		res.Parts = append(res.Parts, PartInfo{
			PartNumber:   pn,
			ETag:         extractETag(e),
			Size:         int64(filer.FileSize(e)),
			LastModified: mod,
		})
	}
	return res, nil
}

// multipartTransaction serializes publish and abort at the same authority. During a known
// handoff a new owner's negative lookup is not proof of absence: reads still
// consult the prior owner. Refuse both mutations until the ring stabilizes.
func (f *FilerStore) multipartTransaction(ctx context.Context, bucket, normKey string, txn *filer_pb.ObjectTransactionRequest) error {
	owner := f.routableWriteOwner(bucket, normKey)
	if f.priorWriteOwner(bucket, normKey) != "" || owner != f.routableWriteOwner(bucket, normKey) {
		return Errorf(ErrConditionalRequestConflict, "multipart ownership is changing")
	}
	if owner != "" {
		return f.callFilerAddr(owner, false, func(client filer_pb.HanzoFilerClient) error {
			return applyObjectTransaction(ctx, client, normKey, txn)
		})
	}
	if f.hasMultipleFilers() {
		return Errorf(ErrNotImplemented, "atomic multipart mutation requires a write owner")
	}
	return f.execObjectTransaction(ctx, "", normKey, txn)
}

func (f *FilerStore) CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []CompletedPart) (PutResult, error) {
	return f.completeMultipartUpload(ctx, bucket, key, uploadID, parts, false)
}

// CompleteMultipartUploadIfAbsent enforces If-None-Match: * at the final
// metadata mutation. A collision leaves the losing upload available to abort.
func (f *FilerStore) CompleteMultipartUploadIfAbsent(ctx context.Context, bucket, key, uploadID string, parts []CompletedPart) (PutResult, error) {
	return f.completeMultipartUpload(ctx, bucket, key, uploadID, parts, true)
}

func (f *FilerStore) completeMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []CompletedPart, ifAbsent bool) (PutResult, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return PutResult{}, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return PutResult{}, err
	}
	if len(parts) == 0 {
		return PutResult{}, Errorf(ErrInvalidPart, "at least one part is required to complete multipart upload")
	}
	var lastPartNo uint32
	for _, p := range parts {
		if p.PartNumber == 0 || p.PartNumber > maxMultipartPartNo {
			return PutResult{}, Errorf(ErrInvalidPart, "invalid part number %d", p.PartNumber)
		}
		if p.PartNumber <= lastPartNo {
			return PutResult{}, Errorf(ErrInvalidPartOrder, "parts must be in strictly ascending order")
		}
		lastPartNo = p.PartNumber
	}

	uploadEntry, err := f.lookupUploadEntry(ctx, bucket, normKey, uploadID)
	if err != nil {
		return PutResult{}, err
	}

	uploadDir := f.uploadsDir(bucket) + "/" + uploadID
	keyFC := f.filerClientForKey(bucket, normKey)
	byPart := make(map[uint32][]*filer_pb.Entry)
	var allPartEntries []*filer_pb.Entry
	err = filer_pb.ReadDirAllEntries(ctx, keyFC, util.FullPath(uploadDir), "", func(entry *filer_pb.Entry, _ bool) error {
		if entry.IsDirectory {
			return nil
		}
		pn, parseErr := parseMultipartPartNumber(entry.Name)
		if parseErr != nil {
			return nil
		}
		byPart[pn] = append(byPart[pn], entry)
		allPartEntries = append(allPartEntries, entry)
		return nil
	})
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return PutResult{}, Errorf(ErrNoSuchUpload, "upload %q not found", uploadID)
		}
		return PutResult{}, err
	}

	selected := make(map[*filer_pb.Entry]struct{}, len(parts))
	var finalChunks []*filer_pb.FileChunk
	var runningOffset int64
	md5Concat := md5.New()

	for idx, reqPart := range parts {
		candidates := byPart[reqPart.PartNumber]
		if len(candidates) == 0 {
			return PutResult{}, Errorf(ErrInvalidPart, "part %d not found", reqPart.PartNumber)
		}
		sort.Slice(candidates, func(i, j int) bool {
			return latestChunkModifiedNs(candidates[i]) > latestChunkModifiedNs(candidates[j])
		})
		wantETag := normalizeETag(reqPart.ETag)
		var matched *filer_pb.Entry
		for _, cand := range candidates {
			if normalizeETag(extractETag(cand)) == wantETag {
				matched = cand
				break
			}
		}
		if matched == nil {
			return PutResult{}, Errorf(ErrInvalidPart, "part %d ETag %q did not match", reqPart.PartNumber, wantETag)
		}
		partSize := int64(filer.FileSize(matched))
		if len(parts) > 1 && idx < len(parts)-1 && f.minPartSize > 0 && partSize < f.minPartSize {
			return PutResult{}, Errorf(ErrEntityTooSmall, "part %d size %d is below minimum %d", reqPart.PartNumber, partSize, f.minPartSize)
		}
		selected[matched] = struct{}{}

		// Accumulate binary MD5 for S3 multipart ETag (<md5-of-md5s>-<N>).
		if rawMd5, decErr := hex.DecodeString(normalizeETag(extractETag(matched))); decErr == nil && len(rawMd5) == md5.Size {
			_, _ = md5Concat.Write(rawMd5)
		} else if matched.Attributes != nil && len(matched.Attributes.Md5) == md5.Size {
			_, _ = md5Concat.Write(matched.Attributes.Md5)
		}

		// Zero-copy stitch: clone FileChunks with monotonically advancing offsets.
		partChunks := matched.GetChunks()
		if len(partChunks) == 0 && len(matched.Content) > 0 {
			// Fallback if an external writer stored a part inline: upload as chunk now.
			upRes, _, upErr := f.uploadBytesToVolumes(ctx, f.objectFullPath(bucket, normKey), bucket, "application/octet-stream", matched.Content, false)
			if upErr != nil {
				return PutResult{}, upErr
			}
			partChunks = upRes.FileChunks
		}
		for _, ch := range partChunks {
			cloned := proto.Clone(ch).(*filer_pb.FileChunk)
			cloned.Offset = runningOffset
			finalChunks = append(finalChunks, cloned)
			runningOffset += int64(cloned.Size)
		}
	}

	multipartETag := fmt.Sprintf("%x-%d", md5Concat.Sum(nil), len(parts))
	now := time.Now().UTC()
	dir, name := f.objectDirAndName(bucket, normKey)
	mimeType := extractContentType(uploadEntry)

	finalEntry := &filer_pb.Entry{
		Name:        name,
		IsDirectory: false,
		Attributes: &filer_pb.FuseAttributes{
			Crtime:   now.Unix(),
			Mtime:    now.Unix(),
			FileMode: f.defaultFileMode,
			Mime:     mimeType,
			FileSize: uint64(runningOffset),
		},
		Chunks: finalChunks,
		Extended: map[string][]byte{
			s3_constants.ExtETagKey:               []byte(multipartETag),
			s3_constants.HanzoUploadId:            []byte(uploadID),
			s3_constants.HanzoMultipartPartsCount: []byte(strconv.Itoa(len(parts))),
		},
	}
	// Copy user metadata and standard headers recorded at CreateMultipartUpload.
	for k, v := range uploadEntry.Extended {
		canonical := http.CanonicalHeaderKey(k)
		if strings.HasPrefix(canonical, s3_constants.AmzUserMetaPrefix) || k == "Cache-Control" || k == "Content-Disposition" || k == "Content-Encoding" || k == "Content-Language" {
			finalEntry.Extended[k] = append([]byte(nil), v...)
		}
	}

	keyMu := f.keyLock(bucket, normKey)
	keyMu.Lock()
	owner := f.routableWriteOwner(bucket, normKey)
	if ifAbsent || owner != "" || f.hasMultipleFilers() {
		txn := &filer_pb.ObjectTransactionRequest{
			LockKey:  f.objectFullPath(bucket, normKey),
			RouteKey: f.objectRouteKey(bucket, normKey),
			Mutations: []*filer_pb.ObjectMutation{{
				Type:      filer_pb.ObjectMutation_PUT,
				Directory: dir,
				Entry:     finalEntry,
			}},
		}
		if ifAbsent {
			txn.Condition = &filer_pb.WriteCondition{Clauses: []*filer_pb.WriteCondition_Clause{{
				Kind: filer_pb.WriteCondition_IF_NOT_EXISTS,
			}}}
			// Under the same owner lock as abort, check staging before linking
			// its chunks. This must be first so old filers reject before PUT.
			txn.Mutations = append([]*filer_pb.ObjectMutation{{
				Type: filer_pb.ObjectMutation_REQUIRE_DIRECTORY, Directory: f.uploadsDir(bucket), Name: uploadID,
			}}, txn.Mutations...)
			err = f.multipartTransaction(ctx, bucket, normKey, txn)
		} else {
			err = f.execObjectTransaction(ctx, f.preferredOwnerForKey(bucket, normKey), normKey, txn)
		}
	} else {
		err = f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
			return filer_pb.CreateEntry(ctx, client, &filer_pb.CreateEntryRequest{
				Directory: dir,
				Entry:     finalEntry,
			})
		})
	}
	keyMu.Unlock()
	if err != nil {
		return PutResult{}, err
	}

	// Clean up superseded/unreferenced parts' volume chunks, then remove the
	// upload directory metadata ONLY (IsDeleteData=false so referenced chunks survive!).
	var unusedChunks []*filer_pb.FileChunk
	for _, pe := range allPartEntries {
		if _, used := selected[pe]; !used {
			unusedChunks = append(unusedChunks, pe.GetChunks()...)
		}
	}
	if len(unusedChunks) > 0 {
		f.deleteOrphanedChunks(unusedChunks)
	}
	_ = filer_pb.Remove(ctx, keyFC, f.uploadsDir(bucket), uploadID, false, true, true, false, nil)

	return PutResult{
		ETag:         multipartETag,
		Size:         runningOffset,
		LastModified: now,
	}, nil
}

func (f *FilerStore) AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return err
	}
	keyMu := f.keyLock(bucket, normKey)
	keyMu.Lock()
	defer keyMu.Unlock()
	if _, err := f.lookupUploadEntry(ctx, bucket, normKey, uploadID); err != nil {
		return err
	}
	// Completion links the part chunks into the destination before dropping
	// staging metadata. A lost reply must not turn a later abort into a
	// deletion of those published chunks. Compare under the destination lock.
	txn := &filer_pb.ObjectTransactionRequest{
		LockKey: f.objectFullPath(bucket, normKey), RouteKey: f.objectRouteKey(bucket, normKey),
		Condition: &filer_pb.WriteCondition{Clauses: []*filer_pb.WriteCondition_Clause{{
			Kind: filer_pb.WriteCondition_IF_EXTENDED_NOT_EQUAL, ExtKey: s3_constants.HanzoUploadId, ExtValue: uploadID,
		}}},
		Mutations: []*filer_pb.ObjectMutation{{Type: filer_pb.ObjectMutation_DELETE, Directory: f.uploadsDir(bucket), Name: uploadID, IsRecursive: true, IsDeleteData: true}},
	}
	if err := f.multipartTransaction(ctx, bucket, normKey, txn); !errors.Is(err, ErrPreconditionFailed) {
		return err
	}
	// Already published. Retire stale staging metadata only.
	txn.Condition = nil
	txn.Mutations[0].IsDeleteData = false
	return f.multipartTransaction(ctx, bucket, normKey, txn)
}

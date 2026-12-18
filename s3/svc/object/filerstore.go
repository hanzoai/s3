// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/security"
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
	defaultMinPartSize int64 = 5 * 1024 * 1024 // 5 MiB S3 standard
	maxMultipartPartNo       = 10000
)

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
	// vidMap / ReaderCache instances when running in-process alongside :9000).
	FilerClient *wdclient.FilerClient
	ReaderCache *filer.ReaderCache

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

	filerClient       *wdclient.FilerClient
	readerCache       *filer.ReaderCache
	lookupFileIdFn    wdclient.LookupFileIdFunctionType
	withFilerClientFn func(streaming bool, fn func(filer_pb.HanzoFilerClient) error) error
	uploadFunc        func(ctx context.Context, data []byte, opt *operation.UploadOption) (*operation.UploadResult, error)

	keyLocks sync.Map // string ("bucket/key") -> *sync.Mutex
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
	return fs
}

// --- filer_pb.FilerClient interface ---

func (f *FilerStore) WithFilerClient(streamingMode bool, fn func(filer_pb.HanzoFilerClient) error) error {
	if f.withFilerClientFn != nil {
		return f.withFilerClientFn(streamingMode, fn)
	}
	filers := f.filers
	if f.filerClient != nil {
		if all := f.filerClient.GetAllFilers(); len(all) > 0 {
			filers = all
		}
	}
	return pb.WithOneOfGrpcFilerClients(streamingMode, filers, f.dialOption, fn)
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
	for _, seg := range strings.Split(k, "/") {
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

func (f *FilerStore) lockKey(bucket, key string) func() {
	k := bucket + "/" + key
	actual, _ := f.keyLocks.LoadOrStore(k, &sync.Mutex{})
	mu := actual.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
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

func (f *FilerStore) requireBucket(ctx context.Context, bucket string) error {
	if err := validateBucketName(bucket); err != nil {
		return err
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
	for k, v := range entry.Extended {
		canonical := http.CanonicalHeaderKey(k)
		if suffix, ok := strings.CutPrefix(canonical, s3_constants.AmzUserMetaPrefix); ok && suffix != "" {
			if meta == nil {
				meta = make(map[string]string)
			}
			meta[strings.ToLower(suffix)] = string(v)
		}
	}
	return cacheControl, meta
}

func applyPutMetadata(entry *filer_pb.Entry, opts PutOptions) {
	if entry.Extended == nil {
		entry.Extended = make(map[string][]byte)
	}
	if opts.CacheControl != "" {
		entry.Extended["Cache-Control"] = []byte(opts.CacheControl)
	}
	for k, v := range opts.Metadata {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if strings.HasPrefix(http.CanonicalHeaderKey(k), s3_constants.AmzUserMetaPrefix) {
			entry.Extended[http.CanonicalHeaderKey(k)] = []byte(v)
		} else {
			entry.Extended[s3_constants.AmzUserMetaPrefix+http.CanonicalHeaderKey(k)] = []byte(v)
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

func (f *FilerStore) bucketHasUserObjects(ctx context.Context, bucket string) (bool, error) {
	var has bool
	var walk func(dir string) error
	walk = func(dir string) error {
		return filer_pb.ReadDirAllEntries(ctx, f, util.FullPath(dir), "", func(entry *filer_pb.Entry, _ bool) error {
			if has {
				return nil
			}
			if dir == f.bucketDir(bucket) && (entry.Name == s3_constants.MultipartUploadsFolder || entry.Name == s3_constants.VersionsFolder) {
				return nil
			}
			if !entry.IsDirectory {
				has = true
				return nil
			}
			return walk(dir + "/" + entry.Name)
		})
	}
	if err := walk(f.bucketDir(bucket)); err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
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
	dir, name := f.objectDirAndName(bucket, normKey)
	entry, err := f.lookupEntry(ctx, dir, name)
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
	dir, name := f.objectDirAndName(bucket, normKey)
	entry, err := f.lookupEntry(ctx, dir, name)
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
			data = append([]byte(nil), entry.Content[start:end+1]...)
		} else if len(entry.Chunks) > 0 {
			data, err = f.readChunksRange(ctx, entry.Chunks, totalSize, start, readSize)
			if err != nil {
				return GetResult{}, err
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
		return nil, &operation.AssignResult{
			Fid:       assignResult.FileId,
			Url:       assignResult.Location.Url,
			PublicUrl: assignResult.Location.PublicUrl,
			Count:     uint64(count),
			Auth:      security.EncodedJwt(assignResult.Auth),
		}, nil
	}
}

func (f *FilerStore) uploadBytesToVolumes(ctx context.Context, filePath, bucket, mimeType string, data []byte, allowInline bool) (*operation.ChunkedUploadResult, [16]byte, error) {
	sum := md5.Sum(data)
	collection := f.collectionName(bucket)
	saveInline := allowInline && f.saveSmallInline && f.smallFileLimit > 0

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
	dir, name := f.objectDirAndName(bucket, normKey)
	existing, err := f.lookupEntry(ctx, dir, name)
	exists := err == nil && existing != nil && !existing.IsDirectory
	if err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return err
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

// --- Put / Delete ---

func (f *FilerStore) Put(ctx context.Context, bucket, key string, data []byte, opts PutOptions) (PutResult, error) {
	if err := f.requireBucket(ctx, bucket); err != nil {
		return PutResult{}, err
	}
	normKey, err := normalizeObjectKey(key)
	if err != nil {
		return PutResult{}, err
	}
	conditional := opts.IfMatch != "" || opts.IfNoneMatch != ""
	var unlock func()
	if conditional {
		// Serialize conditional CAS writes on the same key before uploading so
		// losing contenders fail fast without writing orphaned volume chunks.
		unlock = f.lockKey(bucket, normKey)
		defer unlock()
		if err := f.checkWritePreconditions(ctx, bucket, normKey, opts); err != nil {
			return PutResult{}, err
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
		unlock = f.lockKey(bucket, normKey)
		defer unlock()
	}

	err = f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		return filer_pb.CreateEntry(ctx, client, &filer_pb.CreateEntryRequest{
			Directory: dir,
			Entry:     entry,
		})
	})
	if err != nil {
		f.deleteOrphanedChunks(chunkResult.FileChunks)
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
	unlock := f.lockKey(bucket, normKey)
	defer unlock()

	existing, err := f.lookupEntry(ctx, dir, name)
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if existing == nil {
		return false, nil
	}
	if err := filer_pb.Remove(ctx, f, dir, name, true, false, false, false, nil); err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	f.cleanupEmptyParentDirs(ctx, bucket, dir)
	return true, nil
}

func (f *FilerStore) cleanupEmptyParentDirs(ctx context.Context, bucket, dir string) {
	bucketRoot := f.bucketDir(bucket)
	for cur := dir; cur != bucketRoot && strings.HasPrefix(cur, bucketRoot+"/"); cur = path.Dir(cur) {
		var hasEntries bool
		err := filer_pb.ReadDirAllEntries(ctx, f, util.FullPath(cur), "", func(_ *filer_pb.Entry, _ bool) error {
			hasEntries = true
			return nil
		})
		if err != nil || hasEntries {
			return
		}
		if err := filer_pb.Remove(ctx, f, path.Dir(cur), path.Base(cur), false, false, false, false, nil); err != nil {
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
	var items []listItem
	seenPrefixes := make(map[string]struct{})

	addPrefix := func(cp string) {
		if cp <= marker {
			return
		}
		if _, dup := seenPrefixes[cp]; dup {
			return
		}
		seenPrefixes[cp] = struct{}{}
		items = append(items, listItem{key: cp, isPrefix: true})
	}

	var walk func(relDir string) error
	walk = func(relDir string) error {
		fullDir := bucketRoot
		if relDir != "" {
			fullDir += "/" + relDir
		}
		return filer_pb.ReadDirAllEntries(ctx, f, util.FullPath(fullDir), "", func(entry *filer_pb.Entry, _ bool) error {
			// Skip internal S3 metadata folders at bucket root.
			if relDir == "" && (entry.Name == s3_constants.MultipartUploadsFolder || entry.Name == s3_constants.VersionsFolder) {
				return nil
			}
			relPath := entry.Name
			if relDir != "" {
				relPath = relDir + "/" + entry.Name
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
						} else if dirKey > marker {
							items = append(items, listItem{key: dirKey, info: entryToObjectInfo(dirKey, entry)})
						}
					} else if dirKey > marker {
						items = append(items, listItem{key: dirKey, info: entryToObjectInfo(dirKey, entry)})
					}
				}
				// When delimiter == "/" and dirKey already contains a delimiter past prefix,
				// fold the entire subtree into one CommonPrefix without recursing!
				if delimiter == "/" && strings.HasPrefix(dirKey, prefix) {
					rest := dirKey[len(prefix):]
					if idx := strings.Index(rest, delimiter); idx >= 0 {
						cp := prefix + rest[:idx+len(delimiter)]
						// Only emit the common prefix if the directory actually contains something.
						nonEmpty := false
						_ = filer_pb.ReadDirAllEntries(ctx, f, util.FullPath(bucketRoot+"/"+relPath), "", func(_ *filer_pb.Entry, _ bool) error {
							nonEmpty = true
							return nil
						})
						if nonEmpty {
							addPrefix(cp)
						}
						return nil
					}
				}
				return walk(relPath)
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
			if relPath <= marker {
				return nil
			}
			items = append(items, listItem{key: relPath, info: entryToObjectInfo(relPath, entry)})
			return nil
		})
	}

	if err := walk(""); err != nil && !errors.Is(err, filer_pb.ErrNotFound) {
		return ListResult{}, err
	}

	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })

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

	err = f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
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
	entry, err := f.lookupEntry(ctx, f.uploadsDir(bucket), uploadID)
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
	err = f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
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
	err = filer_pb.ReadDirAllEntries(ctx, f, util.FullPath(uploadDir), "", func(entry *filer_pb.Entry, _ bool) error {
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

func (f *FilerStore) CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []CompletedPart) (PutResult, error) {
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
	byPart := make(map[uint32][]*filer_pb.Entry)
	var allPartEntries []*filer_pb.Entry
	err = filer_pb.ReadDirAllEntries(ctx, f, util.FullPath(uploadDir), "", func(entry *filer_pb.Entry, _ bool) error {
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

	unlock := f.lockKey(bucket, normKey)
	err = f.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		return filer_pb.CreateEntry(ctx, client, &filer_pb.CreateEntryRequest{
			Directory: dir,
			Entry:     finalEntry,
		})
	})
	unlock()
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
	_ = filer_pb.Remove(ctx, f, f.uploadsDir(bucket), uploadID, false, true, true, false, nil)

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
	if _, err := f.lookupUploadEntry(ctx, bucket, normKey, uploadID); err != nil {
		return err
	}
	return filer_pb.Remove(ctx, f, f.uploadsDir(bucket), uploadID, true, true, true, false, nil)
}

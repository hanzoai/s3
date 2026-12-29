// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"hanzo.ai/s3/s3/pb/filer_pb"
	pbrpc "hanzo.ai/s3/s3/pb/rpc"
)

// fakeVolumeServer is an in-process HTTP volume server that speaks the exact
// Hanzo S3 volume protocol: multipart POST /<fid> to store a chunk, GET /<fid>
// (honoring Range headers) to read a chunk, and DELETE /<fid> to reclaim chunks.
type fakeVolumeServer struct {
	srv    *httptest.Server
	addr   string
	mu     sync.RWMutex
	chunks map[string][]byte
	nextID atomic.Uint64
}

func newFakeVolumeServer(t testing.TB) *fakeVolumeServer {
	t.Helper()
	v := &fakeVolumeServer{chunks: make(map[string][]byte)}
	v.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fid := strings.TrimPrefix(r.URL.Path, "/")
		switch r.Method {
		case http.MethodPost, http.MethodPut:
			var data []byte
			var err error
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
				mr, mrErr := r.MultipartReader()
				if mrErr != nil {
					http.Error(w, mrErr.Error(), http.StatusBadRequest)
					return
				}
				part, pErr := mr.NextPart()
				if pErr != nil {
					http.Error(w, pErr.Error(), http.StatusBadRequest)
					return
				}
				data, err = io.ReadAll(part)
			} else {
				data, err = io.ReadAll(r.Body)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := md5.Sum(data)
			etag := hex.EncodeToString(sum[:])
			v.mu.Lock()
			v.chunks[fid] = append([]byte(nil), data...)
			v.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"`+etag+`"`)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"size":%d,"eTag":%q}`, len(data), etag)

		case http.MethodGet, http.MethodHead:
			v.mu.RLock()
			data, ok := v.chunks[fid]
			v.mu.RUnlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			start, end := 0, len(data)-1
			status := http.StatusOK
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
				if len(parts) == 2 {
					if s, err := strconv.Atoi(parts[0]); err == nil && s >= 0 && s < len(data) {
						start = s
						if parts[1] != "" {
							if e, err := strconv.Atoi(parts[1]); err == nil && e >= start {
								if e >= len(data) {
									e = len(data) - 1
								}
								end = e
							}
						}
						status = http.StatusPartialContent
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
					}
				}
			}
			slice := data[start : end+1]
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(status)
			if r.Method == http.MethodGet {
				_, _ = w.Write(slice)
			}

		case http.MethodDelete:
			v.mu.Lock()
			data, ok := v.chunks[fid]
			delete(v.chunks, fid)
			v.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprintf(w, `{"size":%d}`, len(data))

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	v.addr = strings.TrimPrefix(v.srv.URL, "http://")
	return v
}

func (v *fakeVolumeServer) close() { v.srv.Close() }

func (v *fakeVolumeServer) chunkCount() int {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.chunks)
}

func (v *fakeVolumeServer) allocFid() string {
	id := v.nextID.Add(1)
	return fmt.Sprintf("1,%08x%08x", id, id^0xa5a5a5a5)
}

// fakeFilerClient is a thread-safe in-memory HanzoFilerClient backed by a
// fakeVolumeServer for testing real chunked volume read/write/delete flows.
type fakeFilerClient struct {
	filer_pb.HanzoFilerClient
	vol       *fakeVolumeServer
	mu        sync.RWMutex
	entries   map[string]*filer_pb.Entry // fullPath -> Entry
	listCalls atomic.Int64
}

func newFakeFilerClient(vol *fakeVolumeServer) *fakeFilerClient {
	now := time.Now().Unix()
	fc := &fakeFilerClient{
		vol:     vol,
		entries: make(map[string]*filer_pb.Entry),
	}
	fc.entries["/buckets"] = &filer_pb.Entry{
		Name:        "buckets",
		IsDirectory: true,
		Attributes:  &filer_pb.FuseAttributes{Crtime: now, Mtime: now, FileMode: uint32(os.ModeDir | 0755)},
	}
	return fc
}

func cleanFullPath(dir, name string) string {
	d := strings.TrimRight(dir, "/")
	if d == "" {
		return "/" + name
	}
	return d + "/" + name
}

func (fc *fakeFilerClient) ensureParentDirsLocked(dir string) {
	dir = strings.TrimRight(dir, "/")
	if dir == "" || dir == "/" {
		return
	}
	if _, ok := fc.entries[dir]; ok {
		return
	}
	fc.ensureParentDirsLocked(path.Dir(dir))
	now := time.Now().Unix()
	fc.entries[dir] = &filer_pb.Entry{
		Name:        path.Base(dir),
		IsDirectory: true,
		Attributes:  &filer_pb.FuseAttributes{Crtime: now, Mtime: now, FileMode: uint32(os.ModeDir | 0755)},
	}
}

func (fc *fakeFilerClient) LookupDirectoryEntry(_ context.Context, in *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	fc.mu.RLock()
	defer fc.mu.RUnlock()
	e, ok := fc.entries[cleanFullPath(in.Directory, in.Name)]
	if !ok {
		return &filer_pb.LookupDirectoryEntryResponse{}, nil
	}
	return &filer_pb.LookupDirectoryEntryResponse{Entry: proto.Clone(e).(*filer_pb.Entry)}, nil
}

func (fc *fakeFilerClient) CreateEntry(_ context.Context, in *filer_pb.CreateEntryRequest) (*filer_pb.CreateEntryResponse, error) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.ensureParentDirsLocked(in.Directory)
	full := cleanFullPath(in.Directory, in.Entry.Name)
	if !fc.conditionSatisfiedLocked(in.Condition, fc.entries[full]) {
		return &filer_pb.CreateEntryResponse{
			Error:     "precondition failed",
			ErrorCode: filer_pb.FilerError_PRECONDITION_FAILED,
		}, nil
	}
	if in.OExcl {
		if _, exists := fc.entries[full]; exists {
			return &filer_pb.CreateEntryResponse{
				Error:     "entry already exists",
				ErrorCode: filer_pb.FilerError_ENTRY_ALREADY_EXISTS,
			}, nil
		}
	}
	fc.entries[full] = proto.Clone(in.Entry).(*filer_pb.Entry)
	return &filer_pb.CreateEntryResponse{}, nil
}

func (fc *fakeFilerClient) ObjectTransaction(_ context.Context, in *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	condPath := in.LockKey
	if in.ConditionKey != "" {
		condPath = in.ConditionKey
	}
	if !fc.conditionSatisfiedLocked(in.Condition, fc.entries[condPath]) {
		return &filer_pb.ObjectTransactionResponse{
			Error:     "precondition failed",
			ErrorCode: filer_pb.FilerError_PRECONDITION_FAILED,
		}, nil
	}
	for _, m := range in.Mutations {
		switch m.Type {
		case filer_pb.ObjectMutation_REQUIRE_DIRECTORY:
			if entry := fc.entries[cleanFullPath(m.Directory, m.Name)]; entry == nil || !entry.IsDirectory {
				return &filer_pb.ObjectTransactionResponse{Error: "missing directory"}, nil
			}
		case filer_pb.ObjectMutation_PUT:
			fc.ensureParentDirsLocked(m.Directory)
			full := cleanFullPath(m.Directory, m.Entry.Name)
			fc.entries[full] = proto.Clone(m.Entry).(*filer_pb.Entry)
		case filer_pb.ObjectMutation_DELETE:
			fc.deleteEntryLocked(&filer_pb.DeleteEntryRequest{Directory: m.Directory, Name: m.Name, IsRecursive: m.IsRecursive, IsDeleteData: m.IsDeleteData})
		}
	}
	return &filer_pb.ObjectTransactionResponse{}, nil
}

func (fc *fakeFilerClient) conditionSatisfiedLocked(cond *filer_pb.WriteCondition, current *filer_pb.Entry) bool {
	if cond == nil || len(cond.Clauses) == 0 {
		return true
	}
	exists := current != nil
	curETag := ""
	if exists {
		curETag = extractETag(current)
	}
	for _, c := range cond.Clauses {
		switch c.Kind {
		case filer_pb.WriteCondition_IF_EXTENDED_NOT_EQUAL:
			if exists {
				if val, ok := current.Extended[c.ExtKey]; ok && string(val) == c.ExtValue {
					return false
				}
			}
		case filer_pb.WriteCondition_IF_NOT_EXISTS:
			if exists {
				return false
			}
		case filer_pb.WriteCondition_IF_EXISTS:
			if !exists {
				return false
			}
		case filer_pb.WriteCondition_IF_ETAG_MATCH:
			if !exists || !etagMatchesHeader(curETag, strings.Join(c.Etags, ",")) {
				return false
			}
		case filer_pb.WriteCondition_IF_ETAG_NOT_MATCH:
			if exists && etagMatchesHeader(curETag, strings.Join(c.Etags, ",")) {
				return false
			}
		}
	}
	return true
}

func (fc *fakeFilerClient) DeleteEntry(_ context.Context, in *filer_pb.DeleteEntryRequest) (*filer_pb.DeleteEntryResponse, error) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.deleteEntryLocked(in)
	return &filer_pb.DeleteEntryResponse{}, nil
}

func (fc *fakeFilerClient) deleteEntryLocked(in *filer_pb.DeleteEntryRequest) {
	full := cleanFullPath(in.Directory, in.Name)
	e, ok := fc.entries[full]
	if !ok {
		return
	}
	toDelete := []string{full}
	if in.IsRecursive && e.IsDirectory {
		prefix := full + "/"
		for p := range fc.entries {
			if strings.HasPrefix(p, prefix) {
				toDelete = append(toDelete, p)
			}
		}
	}
	for _, p := range toDelete {
		if entry := fc.entries[p]; entry != nil && in.IsDeleteData {
			for _, ch := range entry.GetChunks() {
				fc.vol.mu.Lock()
				delete(fc.vol.chunks, ch.GetFileIdString())
				fc.vol.mu.Unlock()
			}
		}
		delete(fc.entries, p)
	}
}

type sliceListStream struct {
	items []*filer_pb.ListEntriesResponse
	idx   int
}

func (s *sliceListStream) Recv() (*filer_pb.ListEntriesResponse, error) {
	if s.idx >= len(s.items) {
		return nil, io.EOF
	}
	it := s.items[s.idx]
	s.idx++
	return it, nil
}

func (fc *fakeFilerClient) ListEntries(_ context.Context, in *filer_pb.ListEntriesRequest) (pbrpc.ServerStream[filer_pb.ListEntriesResponse], error) {
	fc.listCalls.Add(1)
	fc.mu.RLock()
	defer fc.mu.RUnlock()
	dir := strings.TrimRight(in.Directory, "/")
	var matched []*filer_pb.Entry
	for p, e := range fc.entries {
		if path.Dir(p) != dir || p == dir {
			continue
		}
		if in.Prefix != "" && !strings.HasPrefix(e.Name, in.Prefix) {
			continue
		}
		if in.StartFromFileName != "" {
			if in.InclusiveStartFrom {
				if e.Name < in.StartFromFileName {
					continue
				}
			} else if e.Name <= in.StartFromFileName {
				continue
			}
		}
		matched = append(matched, proto.Clone(e).(*filer_pb.Entry))
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Name < matched[j].Name })
	if in.Limit > 0 && len(matched) > int(in.Limit) {
		matched = matched[:in.Limit]
	}
	items := make([]*filer_pb.ListEntriesResponse, len(matched))
	for i, e := range matched {
		items[i] = &filer_pb.ListEntriesResponse{Entry: e}
	}
	return &sliceListStream{items: items}, nil
}

func (fc *fakeFilerClient) AssignVolume(_ context.Context, _ *filer_pb.AssignVolumeRequest) (*filer_pb.AssignVolumeResponse, error) {
	fid := fc.vol.allocFid()
	return &filer_pb.AssignVolumeResponse{
		FileId: fid,
		Count:  1,
		Location: &filer_pb.Location{
			Url:       fc.vol.addr,
			PublicUrl: fc.vol.addr,
		},
	}, nil
}

func (fc *fakeFilerClient) LookupVolume(_ context.Context, in *filer_pb.LookupVolumeRequest) (*filer_pb.LookupVolumeResponse, error) {
	m := make(map[string]*filer_pb.Locations, len(in.VolumeIds))
	for _, vid := range in.VolumeIds {
		m[vid] = &filer_pb.Locations{
			Locations: []*filer_pb.Location{{Url: fc.vol.addr, PublicUrl: fc.vol.addr}},
		}
	}
	return &filer_pb.LookupVolumeResponse{LocationsMap: m}, nil
}

func (fc *fakeFilerClient) rawEntry(fullPath string) *filer_pb.Entry {
	fc.mu.RLock()
	defer fc.mu.RUnlock()
	e := fc.entries[fullPath]
	if e == nil {
		return nil
	}
	return proto.Clone(e).(*filer_pb.Entry)
}

func newTestFilerStoreServer(t *testing.T, chunkSize int32, minPartSize int64, auth Authorizer) (*Client, *fakeFilerClient, *fakeVolumeServer, func()) {
	t.Helper()
	vol := newFakeVolumeServer(t)
	fc := newFakeFilerClient(vol)
	store := NewFilerStoreWithOptions(FilerStoreOptions{
		BucketsPath: "/buckets",
		ChunkSize:   chunkSize,
		MinPartSize: minPartSize,
		WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error {
			return fn(fc)
		},
	})
	var opts []ServerOption
	if auth != nil {
		opts = append(opts, WithAuthorizer(auth))
	}
	srv, err := Serve("tcp", "127.0.0.1:0", store, opts...)
	if err != nil {
		vol.close()
		t.Fatalf("Serve: %v", err)
	}
	cli, err := Dial("tcp", srv.Addr().String())
	if err != nil {
		srv.Close()
		vol.close()
		t.Fatalf("Dial: %v", err)
	}
	cleanup := func() {
		_ = cli.Close()
		_ = srv.Close()
		vol.close()
	}
	return cli, fc, vol, cleanup
}

func deterministicPayload(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((i*131 + int(seed)*17 + i>>8) & 0xff)
	}
	return b
}

// TestFilerStore_ChunkedVolumes_MultiChunk_AndRanges proves that objects >= 4 KiB
// (including >4 MiB multi-chunk objects) are persisted as real volume chunks
// (NOT inline Entry.Content), read back byte-for-byte, and support cross-chunk
// byte ranges, suffix ranges, and open-ended ranges.
func TestFilerStore_ChunkedVolumes_MultiChunk_AndRanges(t *testing.T) {
	// 2 MiB chunk size so a 5 MiB payload spans 3 distinct volume chunks.
	cli, fc, vol, cleanup := newTestFilerStoreServer(t, 2*1024*1024, -1, nil)
	defer cleanup()

	if err := cli.MakeBucket("media", "us-east-1"); err != nil {
		t.Fatalf("MakeBucket: %v", err)
	}

	// 1. Tiny object (<4 KiB): inline fast path matching s3api.
	tiny := []byte("tiny-inline-lease")
	tinyRes, err := cli.PutObjectWithOptions("media", "leases/tiny.txt", tiny, PutOptions{
		ContentType:  "text/plain",
		CacheControl: "no-store",
		Metadata:     map[string]string{"owner": "hanzo-cloud"},
	})
	if err != nil {
		t.Fatalf("PutObject tiny: %v", err)
	}
	if e := fc.rawEntry("/buckets/media/leases/tiny.txt"); e == nil || len(e.Content) != len(tiny) || len(e.Chunks) != 0 {
		t.Fatalf("expected tiny object inline in filer entry, got %+v", e)
	}

	// 2. Large >4 MiB multi-chunk object (5 MiB + 123 bytes -> 3 volume chunks).
	const bigSize = 5*1024*1024 + 123
	bigPayload := deterministicPayload(bigSize, 7)
	bigRes, err := cli.PutObjectWithOptions("media", "weights/model.bin", bigPayload, PutOptions{
		ContentType:  "application/octet-stream",
		CacheControl: "public, max-age=3600",
		Metadata:     map[string]string{"sha-tag": "v1", "Env": "prod"},
	})
	if err != nil {
		t.Fatalf("PutObject 5 MiB: %v", err)
	}
	wantSum := md5.Sum(bigPayload)
	wantETag := hex.EncodeToString(wantSum[:])
	if bigRes.ETag != wantETag || bigRes.Size != bigSize {
		t.Fatalf("PutObject 5 MiB result = %+v, want etag=%s size=%d", bigRes, wantETag, bigSize)
	}

	// Verify entry stored as 3 volume chunks and ZERO inline Entry.Content!
	raw := fc.rawEntry("/buckets/media/weights/model.bin")
	if raw == nil {
		t.Fatal("missing filer entry for 5 MiB object")
	}
	if len(raw.Content) != 0 {
		t.Fatalf("5 MiB object unexpectedly stored inline (%d bytes)", len(raw.Content))
	}
	if len(raw.Chunks) != 3 {
		t.Fatalf("expected 3 volume chunks for 5 MiB @ 2 MiB chunkSize, got %d", len(raw.Chunks))
	}
	if vol.chunkCount() != 3 {
		t.Fatalf("expected 3 chunks on volume server, got %d", vol.chunkCount())
	}

	// 3. StatObject verifies metadata without reading volume chunks.
	st, err := cli.StatObject("media", "weights/model.bin")
	if err != nil {
		t.Fatalf("StatObject: %v", err)
	}
	if st.Size != bigSize || st.ETag != wantETag || st.ContentType != "application/octet-stream" ||
		st.CacheControl != "public, max-age=3600" || st.Metadata["sha-tag"] != "v1" || st.Metadata["env"] != "prod" {
		t.Fatalf("StatObject mismatch: %+v", st)
	}

	// 4. Full GetObject reads all 3 chunks back byte-for-byte.
	got, err := cli.GetObjectWithOptions("media", "weights/model.bin", GetOptions{})
	if err != nil {
		t.Fatalf("GetObject full: %v", err)
	}
	if !bytes.Equal(got.Data, bigPayload) || got.IsPartial || got.ETag != wantETag || got.Size != bigSize {
		t.Fatalf("GetObject full mismatch: len=%d partial=%v etag=%s", len(got.Data), got.IsPartial, got.ETag)
	}

	// 5. Cross-chunk byte Range spanning chunk 0 -> chunk 1 -> chunk 2!
	rStart := int64(2*1024*1024 - 512)
	rEnd := int64(4*1024*1024 + 511)
	rGot, err := cli.GetObjectWithOptions("media", "weights/model.bin", GetOptions{
		HasRange:   true,
		RangeStart: rStart,
		RangeEnd:   rEnd,
	})
	if err != nil {
		t.Fatalf("GetObject cross-chunk range: %v", err)
	}
	if !rGot.IsPartial || rGot.ContentRangeStart != rStart || rGot.ContentRangeEnd != rEnd || rGot.Size != bigSize {
		t.Fatalf("Range header fields mismatch: %+v", rGot.ObjectInfo)
	}
	if !bytes.Equal(rGot.Data, bigPayload[rStart:rEnd+1]) {
		t.Fatal("cross-chunk range payload mismatch")
	}

	// 6. Open-ended range (last 1000 bytes via RangeStart, RangeEnd=-1).
	openStart := int64(bigSize - 1000)
	oGot, err := cli.GetObjectWithOptions("media", "weights/model.bin", GetOptions{
		HasRange:   true,
		RangeStart: openStart,
		RangeEnd:   -1,
	})
	if err != nil || !bytes.Equal(oGot.Data, bigPayload[openStart:]) {
		t.Fatalf("open-ended range failed: err=%v len=%d", err, len(oGot.Data))
	}

	// 7. Suffix range (last 256 bytes via RangeStart=-1, RangeEnd=256).
	sGot, err := cli.GetObjectWithOptions("media", "weights/model.bin", GetOptions{
		HasRange:   true,
		RangeStart: -1,
		RangeEnd:   256,
	})
	if err != nil || !bytes.Equal(sGot.Data, bigPayload[bigSize-256:]) {
		t.Fatalf("suffix range failed: err=%v len=%d", err, len(sGot.Data))
	}

	// 8. Out-of-bounds range -> ErrInvalidRange.
	if _, err := cli.GetObjectWithOptions("media", "weights/model.bin", GetOptions{
		HasRange:   true,
		RangeStart: bigSize + 10,
		RangeEnd:   bigSize + 20,
	}); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("out-of-bounds range err = %v, want ErrInvalidRange", err)
	}

	// 9. Read conditionals: IfMatch mismatch -> ErrPreconditionFailed, IfNoneMatch match -> ErrNotModified.
	if _, err := cli.GetObjectWithOptions("media", "weights/model.bin", GetOptions{IfMatch: "deadbeef"}); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("Get IfMatch mismatch err = %v, want ErrPreconditionFailed", err)
	}
	if _, err := cli.GetObjectWithOptions("media", "weights/model.bin", GetOptions{IfNoneMatch: wantETag}); !errors.Is(err, ErrNotModified) {
		t.Fatalf("Get IfNoneMatch match err = %v, want ErrNotModified", err)
	}

	// 10. DeleteObject reclaims volume chunks and is idempotent.
	deleted, err := cli.DeleteObject("media", "weights/model.bin")
	if err != nil || !deleted {
		t.Fatalf("DeleteObject = (%v, %v), want (true, nil)", deleted, err)
	}
	if vol.chunkCount() != 0 {
		t.Fatalf("expected 0 chunks remaining after DeleteObject, got %d", vol.chunkCount())
	}
	deleted2, err := cli.DeleteObject("media", "weights/model.bin")
	if err != nil || deleted2 {
		t.Fatalf("second DeleteObject = (%v, %v), want (false, nil)", deleted2, err)
	}
	_ = tinyRes
}

// TestFilerStore_BucketCRUD_ListPagination_CAS_Multipart exercises every RPC
// including concurrent CAS race safety, paginated ListObjects with delimiter,
// and chunk-stitched MultipartUpload + Abort cleanup.
func TestFilerStore_BucketCRUD_ListPagination_CAS_Multipart(t *testing.T) {
	cli, _, vol, cleanup := newTestFilerStoreServer(t, 1024*1024, -1, nil)
	defer cleanup()

	// --- Bucket CRUD ---
	if ok, err := cli.BucketExists("alpha"); err != nil || ok {
		t.Fatalf("BucketExists(missing) = (%v, %v)", ok, err)
	}
	if err := cli.MakeBucket("alpha", "us-east-1"); err != nil {
		t.Fatalf("MakeBucket(alpha): %v", err)
	}
	if err := cli.MakeBucket("alpha", "us-east-1"); !errors.Is(err, ErrBucketAlreadyOwnedByYou) {
		t.Fatalf("duplicate MakeBucket err = %v, want ErrBucketAlreadyOwnedByYou", err)
	}
	if err := cli.MakeBucket("beta", "us-east-1"); err != nil {
		t.Fatalf("MakeBucket(beta): %v", err)
	}
	if ok, err := cli.BucketExists("alpha"); err != nil || !ok {
		t.Fatalf("BucketExists(alpha) = (%v, %v)", ok, err)
	}
	buckets, err := cli.ListBuckets()
	if err != nil || len(buckets) != 2 || buckets[0].Name != "alpha" || buckets[1].Name != "beta" {
		t.Fatalf("ListBuckets = %+v, err=%v", buckets, err)
	}

	// --- CAS (IfNoneMatch / IfMatch) + Concurrency Race ---
	const casWorkers = 12
	var winners atomic.Int32
	var conflicts atomic.Int32
	var wg sync.WaitGroup
	casBody := deterministicPayload(8*1024, 3) // >4 KiB so it exercises volume chunk cleanup on lost CAS!
	for i := 0; i < casWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cli.PutObjectWithOptions("alpha", "locks/leader", casBody, PutOptions{IfNoneMatch: "*"})
			if err == nil {
				winners.Add(1)
			} else if errors.Is(err, ErrPreconditionFailed) {
				conflicts.Add(1)
			} else {
				t.Errorf("unexpected CAS error: %v", err)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 || conflicts.Load() != casWorkers-1 {
		t.Fatalf("CAS IfNoneMatch:* winners=%d conflicts=%d, want 1 and %d", winners.Load(), conflicts.Load(), casWorkers-1)
	}
	if vol.chunkCount() != 1 {
		t.Fatalf("expected exactly 1 volume chunk after CAS race (orphans cleaned), got %d", vol.chunkCount())
	}

	st, err := cli.StatObject("alpha", "locks/leader")
	if err != nil {
		t.Fatalf("StatObject locks/leader: %v", err)
	}
	if _, err := cli.PutObjectWithOptions("alpha", "locks/leader", []byte("stale"), PutOptions{IfMatch: "00000000000000000000000000000000"}); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("stale IfMatch err = %v, want ErrPreconditionFailed", err)
	}
	updated, err := cli.PutObjectWithOptions("alpha", "locks/leader", []byte("v2"), PutOptions{IfMatch: st.ETag})
	if err != nil || updated.Size != 2 {
		t.Fatalf("valid IfMatch update failed: %+v, %v", updated, err)
	}

	// Non-empty RemoveBucket rejected without force, succeeds with force.
	if err := cli.RemoveBucket("alpha", false); !errors.Is(err, ErrBucketNotEmpty) {
		t.Fatalf("RemoveBucket(non-empty) = %v, want ErrBucketNotEmpty", err)
	}
	if err := cli.RemoveBucket("beta", false); err != nil {
		t.Fatalf("RemoveBucket(empty beta): %v", err)
	}
	if err := cli.RemoveBucket("missing-bucket", false); !errors.Is(err, ErrNoSuchBucket) {
		t.Fatalf("RemoveBucket(missing) = %v, want ErrNoSuchBucket", err)
	}

	// --- ListObjects Pagination & Delimiter ---
	keys := []string{"d/a.txt", "d/b.txt", "d/c.txt", "d/sub1/x.txt", "d/sub1/y.txt", "d/sub2/z.txt", "root.txt"}
	for _, k := range keys {
		if _, err := cli.PutObject("alpha", k, []byte("v-"+k), "text/plain"); err != nil {
			t.Fatalf("PutObject %s: %v", k, err)
		}
	}
	// Shallow listing under "d/" with delimiter "/" and MaxKeys=2 pagination.
	var gotObjs []string
	var gotPrefixes []string
	marker := ""
	pages := 0
	for {
		pages++
		page, err := cli.ListObjects("alpha", ListOptions{
			Prefix:    "d/",
			Delimiter: "/",
			Marker:    marker,
			MaxKeys:   2,
		})
		if err != nil {
			t.Fatalf("ListObjects page %d: %v", pages, err)
		}
		for _, o := range page.Objects {
			gotObjs = append(gotObjs, o.Key)
		}
		gotPrefixes = append(gotPrefixes, page.CommonPrefixes...)
		if !page.IsTruncated {
			break
		}
		marker = page.NextMarker
		if pages > 10 {
			t.Fatal("ListObjects pagination did not terminate")
		}
	}
	if pages < 3 {
		t.Fatalf("expected >=3 pages with MaxKeys=2 across 5 items, got %d", pages)
	}
	wantObjs := []string{"d/a.txt", "d/b.txt", "d/c.txt"}
	wantPrefixes := []string{"d/sub1/", "d/sub2/"}
	if strings.Join(gotObjs, ",") != strings.Join(wantObjs, ",") {
		t.Fatalf("ListObjects objects = %v, want %v", gotObjs, wantObjs)
	}
	if strings.Join(gotPrefixes, ",") != strings.Join(wantPrefixes, ",") {
		t.Fatalf("ListObjects prefixes = %v, want %v", gotPrefixes, wantPrefixes)
	}

	// --- MultipartUpload (Create, UploadPart, ListParts, Complete, Abort) ---
	upID, err := cli.CreateMultipartUpload("alpha", "mp/assembled.bin", PutOptions{
		ContentType:  "application/x-hanzo-mp",
		CacheControl: "private",
		Metadata:     map[string]string{"part-test": "yes"},
	})
	if err != nil || upID == "" {
		t.Fatalf("CreateMultipartUpload: id=%q err=%v", upID, err)
	}
	p1Data := deterministicPayload(2*1024*1024+17, 1)
	p2Data := deterministicPayload(2*1024*1024+31, 2)
	p3Data := []byte("final-tail-bytes")

	p1, err := cli.UploadPart("alpha", "mp/assembled.bin", upID, 1, p1Data)
	if err != nil {
		t.Fatalf("UploadPart 1: %v", err)
	}
	p2, err := cli.UploadPart("alpha", "mp/assembled.bin", upID, 2, p2Data)
	if err != nil {
		t.Fatalf("UploadPart 2: %v", err)
	}
	p3, err := cli.UploadPart("alpha", "mp/assembled.bin", upID, 3, p3Data)
	if err != nil {
		t.Fatalf("UploadPart 3: %v", err)
	}

	listed, err := cli.ListParts("alpha", "mp/assembled.bin", upID, 0, 2)
	if err != nil || !listed.IsTruncated || len(listed.Parts) != 2 || listed.NextPartNumberMarker != 2 {
		t.Fatalf("ListParts page 1 = %+v, err=%v", listed, err)
	}
	listed2, err := cli.ListParts("alpha", "mp/assembled.bin", upID, listed.NextPartNumberMarker, 2)
	if err != nil || listed2.IsTruncated || len(listed2.Parts) != 1 || listed2.Parts[0].PartNumber != 3 {
		t.Fatalf("ListParts page 2 = %+v, err=%v", listed2, err)
	}

	// Out-of-order parts rejected.
	if _, err := cli.CompleteMultipartUpload("alpha", "mp/assembled.bin", upID, []CompletedPart{
		{PartNumber: 2, ETag: p2.ETag},
		{PartNumber: 1, ETag: p1.ETag},
	}); !errors.Is(err, ErrInvalidPartOrder) {
		t.Fatalf("out-of-order CompleteMultipartUpload err = %v, want ErrInvalidPartOrder", err)
	}

	comp, err := cli.CompleteMultipartUpload("alpha", "mp/assembled.bin", upID, []CompletedPart{
		{PartNumber: 1, ETag: p1.ETag},
		{PartNumber: 2, ETag: p2.ETag},
		{PartNumber: 3, ETag: p3.ETag},
	})
	if err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	wantAll := append(append(append([]byte{}, p1Data...), p2Data...), p3Data...)
	if comp.Size != int64(len(wantAll)) || !strings.HasSuffix(comp.ETag, "-3") {
		t.Fatalf("CompleteMultipartUpload result = %+v, want size=%d suffix=-3", comp, len(wantAll))
	}

	// Read back full assembled >4 MiB object + range crossing part 1->2->3 boundary!
	gotFull, err := cli.GetObjectWithOptions("alpha", "mp/assembled.bin", GetOptions{})
	if err != nil {
		t.Fatalf("GetObject multipart full: %v", err)
	}
	if !bytes.Equal(gotFull.Data, wantAll) || gotFull.ContentType != "application/x-hanzo-mp" ||
		gotFull.CacheControl != "private" || gotFull.Metadata["part-test"] != "yes" {
		t.Fatalf("GetObject multipart mismatch: len=%d ct=%s cc=%s meta=%v", len(gotFull.Data), gotFull.ContentType, gotFull.CacheControl, gotFull.Metadata)
	}
	boundaryStart := int64(len(p1Data) + len(p2Data) - 8)
	gotBoundary, err := cli.GetObjectWithOptions("alpha", "mp/assembled.bin", GetOptions{
		HasRange:   true,
		RangeStart: boundaryStart,
		RangeEnd:   int64(len(wantAll) - 1),
	})
	if err != nil || !bytes.Equal(gotBoundary.Data, wantAll[boundaryStart:]) {
		t.Fatalf("multipart cross-part range failed: err=%v", err)
	}

	// AbortMultipartUpload cleans up uploaded volume chunks and rejects second abort.
	chunksBeforeAbort := vol.chunkCount()
	abortID, err := cli.CreateMultipartUpload("alpha", "mp/aborted.bin", PutOptions{})
	if err != nil {
		t.Fatalf("CreateMultipartUpload abort: %v", err)
	}
	if _, err := cli.UploadPart("alpha", "mp/aborted.bin", abortID, 1, deterministicPayload(16*1024, 9)); err != nil {
		t.Fatalf("UploadPart abort: %v", err)
	}
	if vol.chunkCount() != chunksBeforeAbort+1 {
		t.Fatalf("expected 1 new volume chunk before abort, got %d vs %d", vol.chunkCount(), chunksBeforeAbort)
	}
	if err := cli.AbortMultipartUpload("alpha", "mp/aborted.bin", abortID); err != nil {
		t.Fatalf("AbortMultipartUpload: %v", err)
	}
	if vol.chunkCount() != chunksBeforeAbort {
		t.Fatalf("AbortMultipartUpload leaked volume chunks: got %d, want %d", vol.chunkCount(), chunksBeforeAbort)
	}
	if err := cli.AbortMultipartUpload("alpha", "mp/aborted.bin", abortID); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("second AbortMultipartUpload err = %v, want ErrNoSuchUpload", err)
	}
}

type staticTestAuth struct{}

func (staticTestAuth) Authorize(_ context.Context, creds Credentials, action, bucket, _ string) error {
	switch {
	case creds.AccessKey == "admin-ak" && creds.SecretKey == "admin-sk":
		return nil
	case creds.AccessKey == "bucket-a-ak" && creds.SecretKey == "bucket-a-sk":
		if action == ActionList && bucket == "" {
			return nil
		}
		if bucket == "bucket-a" && (action == ActionRead || action == ActionWrite || action == ActionList) {
			return nil
		}
		return ErrAccessDenied
	default:
		return ErrAccessDenied
	}
}

func (staticTestAuth) CanListBucket(_ context.Context, creds Credentials, bucket string) bool {
	if creds.AccessKey == "admin-ak" && creds.SecretKey == "admin-sk" {
		return true
	}
	return creds.AccessKey == "bucket-a-ak" && creds.SecretKey == "bucket-a-sk" && bucket == "bucket-a"
}

// TestFilerStore_Authorization_RejectsUnauthorizedCallers proves per-RPC
// AccessKey/SecretKey enforcement and ListBuckets filtering over rpc.Call.Cap.
func TestFilerStore_Authorization_RejectsUnauthorizedCallers(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	fc := newFakeFilerClient(vol)
	store := NewFilerStoreWithOptions(FilerStoreOptions{
		WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error { return fn(fc) },
	})
	srv, err := Serve("tcp", "127.0.0.1:0", store, WithAuthorizer(staticTestAuth{}))
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	defer srv.Close()

	adminCli, err := Dial("tcp", srv.Addr().String(), WithCredentials("admin-ak", "admin-sk"))
	if err != nil {
		t.Fatalf("Dial admin: %v", err)
	}
	defer adminCli.Close()

	tenantCli, err := Dial("tcp", srv.Addr().String(), WithCredentials("bucket-a-ak", "bucket-a-sk"))
	if err != nil {
		t.Fatalf("Dial tenant: %v", err)
	}
	defer tenantCli.Close()

	anonCli, err := Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatalf("Dial anon: %v", err)
	}
	defer anonCli.Close()

	if err := adminCli.MakeBucket("bucket-a", ""); err != nil {
		t.Fatalf("admin MakeBucket(bucket-a): %v", err)
	}
	if err := adminCli.MakeBucket("bucket-b", ""); err != nil {
		t.Fatalf("admin MakeBucket(bucket-b): %v", err)
	}

	// Unauthenticated caller is rejected across operations.
	if _, err := anonCli.ListBuckets(); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("anon ListBuckets err = %v, want ErrAccessDenied", err)
	}
	if _, err := anonCli.PutObject("bucket-a", "k", []byte("x"), "text/plain"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("anon PutObject err = %v, want ErrAccessDenied", err)
	}

	// Tenant scoped to bucket-a succeeds on bucket-a, denied on bucket-b, and sees only bucket-a in ListBuckets.
	if _, err := tenantCli.PutObject("bucket-a", "ok.txt", []byte("allowed"), "text/plain"); err != nil {
		t.Fatalf("tenant PutObject(bucket-a): %v", err)
	}
	if _, err := tenantCli.PutObject("bucket-b", "nope.txt", []byte("denied"), "text/plain"); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("tenant PutObject(bucket-b) err = %v, want ErrAccessDenied", err)
	}
	if err := tenantCli.MakeBucket("bucket-c", ""); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("tenant MakeBucket err = %v, want ErrAccessDenied", err)
	}
	if err := tenantCli.RemoveBucket("bucket-a", false); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("tenant RemoveBucket err = %v, want ErrAccessDenied", err)
	}
	bks, err := tenantCli.ListBuckets()
	if err != nil || len(bks) != 1 || bks[0].Name != "bucket-a" {
		t.Fatalf("tenant ListBuckets = %+v, err=%v, want [bucket-a]", bks, err)
	}
}

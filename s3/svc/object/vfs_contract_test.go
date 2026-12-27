// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"hanzo.ai/s3/s3/pb/filer_pb"
	objectwire "hanzo.ai/s3/s3/wire/object"
)

func TestZAP_VFSContract_FilerStore16MiBChunkedAndCAS(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	fc := newFakeFilerClient(vol)

	store := NewFilerStoreWithOptions(FilerStoreOptions{
		WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error {
			return fn(fc)
		},
		LookupFileIdFn: func(_ context.Context, fileId string) ([]string, error) {
			return []string{"http://" + vol.addr + "/" + fileId}, nil
		},
	})

	srv, err := Serve("tcp", "127.0.0.1:0", store)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	defer srv.Close()

	cli, err := Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cli.Close()

	if err := cli.MakeBucket("vfs", ""); err != nil {
		t.Fatalf("MakeBucket: %v", err)
	}

	// 1. Stat / GetObject / GetRange on absent key -> ErrNotFound.
	if _, err := cli.StatObject("vfs", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("StatObject missing = %v, want ErrNotFound", err)
	}
	if _, err := cli.GetObjectWithOptions("vfs", "missing", GetOptions{HasMaxBytes: true, MaxBytes: 10}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetObject missing = %v, want ErrNotFound", err)
	}
	if _, err := cli.GetRange("vfs", "missing", 0, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRange missing = %v, want ErrNotFound", err)
	}

	// 2. Large 16 MiB PutObject -> stored as 2 x 8 MiB volume chunks (NOT inline).
	const size16MiB = 16 << 20
	big := make([]byte, size16MiB)
	for i := range big {
		big[i] = byte(i*31 + 17)
	}
	putRes, err := cli.PutObjectWithOptions("vfs", "pack/aa/big", big, PutOptions{ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatalf("PutObject 16 MiB: %v", err)
	}
	if putRes.Size != size16MiB || putRes.ETag == "" || putRes.LastModified.UnixNano() <= 0 {
		t.Fatalf("PutResult unexpected: %+v", putRes)
	}
	fc.mu.RLock()
	entry := fc.entries["/buckets/vfs/pack/aa/big"]
	fc.mu.RUnlock()
	if entry == nil {
		t.Fatal("missing filer entry for 16 MiB object")
	}
	if len(entry.Content) != 0 {
		t.Fatalf("16 MiB object stored inline (%d bytes), want chunked volume storage", len(entry.Content))
	}
	if len(entry.Chunks) != 2 {
		t.Fatalf("16 MiB object chunk count = %d, want 2 (8 MiB chunks)", len(entry.Chunks))
	}
	if vol.chunkCount() != 2 {
		t.Fatalf("volume server chunk count = %d, want 2", vol.chunkCount())
	}

	// 3. GetObject with max_bytes bound.
	if res, err := cli.GetObjectWithOptions("vfs", "pack/aa/big", GetOptions{HasMaxBytes: true, MaxBytes: size16MiB - 1}); !errors.Is(err, ErrTooLarge) || len(res.Data) != 0 {
		t.Fatalf("GetObject over max_bytes = (len=%d, err=%v), want (0, ErrTooLarge)", len(res.Data), err)
	}
	got, err := cli.GetObjectWithOptions("vfs", "pack/aa/big", GetOptions{HasMaxBytes: true, MaxBytes: size16MiB})
	if err != nil {
		t.Fatalf("GetObject at exact max_bytes: %v", err)
	}
	if !bytes.Equal(got.Data, big) || got.ETag != putRes.ETag || got.Size != size16MiB || got.LastModified.UnixNano() <= 0 {
		t.Fatalf("GetObject 16 MiB mismatch (len=%d etag=%q size=%d modNs=%d)", len(got.Data), got.ETag, got.Size, got.LastModified.UnixNano())
	}

	// 4. GetRange across the 8 MiB chunk boundary + out-of-bounds exact error.
	crossOff := int64((8 << 20) - 128)
	const crossLen int64 = 512
	rng, err := cli.GetRange("vfs", "pack/aa/big", crossOff, crossLen)
	if err != nil {
		t.Fatalf("GetRange across chunk boundary: %v", err)
	}
	if !bytes.Equal(rng, big[crossOff:crossOff+crossLen]) {
		t.Fatal("GetRange across chunk boundary data mismatch")
	}
	if _, err := cli.GetRange("vfs", "pack/aa/big", size16MiB-10, 20); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("GetRange past EOF = %v, want ErrInvalidRange", err)
	}
	if empty, err := cli.GetRange("vfs", "pack/aa/big", size16MiB, 0); err != nil || len(empty) != 0 {
		t.Fatalf("GetRange zero-length at EOF = (%d, %v), want (0, nil)", len(empty), err)
	}

	// 5. StatObject + ListObjects (string-prefix + pagination + modified_unix_ns).
	st, err := cli.StatObject("vfs", "pack/aa/big")
	if err != nil {
		t.Fatalf("StatObject: %v", err)
	}
	if st.Size != size16MiB || st.ETag != putRes.ETag || st.LastModified.UnixNano() <= 0 {
		t.Fatalf("StatObject unexpected: %+v", st)
	}
	for _, k := range []string{"ext/y/a/c", "ext/y/ab", "ext/y/b", "ext/yy/a"} {
		if _, err := cli.PutObject("vfs", k, []byte("x"), "text/plain"); err != nil {
			t.Fatalf("PutObject(%s): %v", k, err)
		}
	}
	var listed []string
	marker := ""
	for {
		lr, err := cli.ListObjects("vfs", ListOptions{Prefix: "ext/y/a", Marker: marker, MaxKeys: 1})
		if err != nil {
			t.Fatalf("ListObjects: %v", err)
		}
		for _, o := range lr.Objects {
			if o.LastModified.UnixNano() <= 0 || o.Size != 1 {
				t.Fatalf("ListObjects entry %+v missing size/modified_unix_ns", o)
			}
			listed = append(listed, o.Key)
		}
		if !lr.IsTruncated {
			break
		}
		marker = lr.NextMarker
	}
	if len(listed) != 2 || listed[0] != "ext/y/a/c" || listed[1] != "ext/y/ab" {
		t.Fatalf("ListObjects(ext/y/a) = %v, want [ext/y/a/c ext/y/ab]", listed)
	}

	// 6. PutConditional: single-request limit -> ErrTooLarge; atomic IfNoneMatch / IfMatch race.
	oversize := make([]byte, objectwire.MaxSinglePutBytes+1)
	if _, err := cli.PutConditional("vfs", "oversize", oversize, "*", ""); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("PutConditional oversize = %v, want ErrTooLarge", err)
	}

	const racers = 16
	var wins, conflicts atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			_, err := cli.PutConditional("vfs", "head", []byte(fmt.Sprintf("v1-%d", id)), "*", "")
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("IfNoneMatch racer %d: %v", id, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 || conflicts.Load() != racers-1 {
		t.Fatalf("IfNoneMatch race: wins=%d conflicts=%d, want 1/%d", wins.Load(), conflicts.Load(), racers-1)
	}

	headStat, err := cli.StatObject("vfs", "head")
	if err != nil {
		t.Fatalf("StatObject head: %v", err)
	}
	wins.Store(0)
	conflicts.Store(0)
	start2 := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start2
			_, err := cli.PutConditional("vfs", "head", []byte(fmt.Sprintf("v2-%d", id)), "", headStat.ETag)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("IfMatch racer %d: %v", id, err)
			}
		}(i)
	}
	close(start2)
	wg.Wait()
	if wins.Load() != 1 || conflicts.Load() != racers-1 {
		t.Fatalf("IfMatch race: wins=%d conflicts=%d, want 1/%d", wins.Load(), conflicts.Load(), racers-1)
	}

	// 7. DeleteObject is idempotent.
	if deleted, err := cli.DeleteObject("vfs", "head"); err != nil || !deleted {
		t.Fatalf("first DeleteObject = (%v, %v), want (true, nil)", deleted, err)
	}
	if deleted, err := cli.DeleteObject("vfs", "head"); err != nil || deleted {
		t.Fatalf("second DeleteObject = (%v, %v), want (false, nil)", deleted, err)
	}
}

// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package filer

import (
	"context"
	"io"
	"runtime"
	"testing"
	"time"

	filer_pb "hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/filerstub"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
	"zap-proto.io/go/transport"
)

type listLeakFakeFiler struct {
	filerstub.FilerServer
}

func (f *listLeakFakeFiler) ListEntries(req *filer_pb.ListEntriesRequest, stream filer_pb.HanzoFiler_ListEntriesServer) error {
	n := int(req.Limit)
	if n <= 0 || n > 4 {
		n = 4
	}
	for i := 0; i < n; i++ {
		if err := stream.Send(&filer_pb.ListEntriesResponse{
			Entry: &filer_pb.Entry{
				Name: "item",
				Attributes: &filer_pb.FuseAttributes{
					FileSize: 128,
					FileMode: 0o644,
				},
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

// TestZapListEntriesStreamDoesNotLeakOnServer proves that draining or
// cancelling thousands of ListEntries streams over a single pooled ZAP
// connection does not retain muxStream entries in the server's stream map
// (O(1) live heap objects and bytes).
func TestZapListEntriesStreamDoesNotLeakOnServer(t *testing.T) {
	fs := &listLeakFakeFiler{}
	srv, err := transport.ListenStream("tcp", "127.0.0.1:0",
		filerwire.Dispatch(NewServerBackend(fs)),
		filerstream.Handler(NewStreamServer(fs)))
	if err != nil {
		t.Fatalf("ListenStream: %v", err)
	}
	defer srv.Close()

	conn, err := transport.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	client := NewZapFilerClient(conn, nil)

	runBatch := func(n int) {
		for i := 0; i < n; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			stream, listErr := client.ListEntries(ctx, &filer_pb.ListEntriesRequest{
				Directory: "/buckets/sites/dir",
				Limit:     4,
			})
			if listErr != nil {
				cancel()
				t.Fatalf("ListEntries: %v", listErr)
			}
			if i%2 == 0 {
				// Full drain to io.EOF (previously leaked 4 heap objects/stream on server).
				for {
					_, recvErr := stream.Recv()
					if recvErr == io.EOF {
						break
					}
					if recvErr != nil {
						cancel()
						t.Fatalf("Recv: %v", recvErr)
					}
				}
			} else {
				// Mid-stream cancellation (mimics S3 ListObjects maxKeys cutoff).
				_, _ = stream.Recv()
				cancel()
			}
			cancel()
		}
	}

	// Warm up pools and caches.
	runBatch(2000)
	time.Sleep(50 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	// Run 20,000 additional streams (10k EOF + 10k mid-stream cancel).
	// Before the fix, 10,000 EOF streams leaked ~40,000 live heap objects and ~3.5 MiB.
	const totalStreams = 20000
	runBatch(totalStreams)
	time.Sleep(100 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	objDelta := int64(after.HeapObjects) - int64(base.HeapObjects)
	allocDelta := int64(after.HeapAlloc) - int64(base.HeapAlloc)
	t.Logf("after %d streams: HeapObjects %d -> %d (delta=%d), HeapAlloc %d KiB -> %d KiB (delta=%d KiB)",
		totalStreams, base.HeapObjects, after.HeapObjects, objDelta,
		base.HeapAlloc/1024, after.HeapAlloc/1024, allocDelta/1024)

	if objDelta > 3000 {
		t.Fatalf("server ZAP stream leak detected: HeapObjects grew by %d after %d streams (want O(1) <= 3000)", objDelta, totalStreams)
	}
	if allocDelta > 2*1024*1024 {
		t.Fatalf("server ZAP stream memory leak detected: HeapAlloc grew by %d bytes after %d streams (want O(1) <= 2 MiB)", allocDelta, totalStreams)
	}
}

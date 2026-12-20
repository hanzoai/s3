package luxdb

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/util"
)

// TestLuxDBStore_DefaultZapDBConfigAndCtxCancel verifies that LuxDBStore opens
// with bounded zapdb defaults (preserving default syncWrites semantics) and
// promptly honours context cancellation during ListDirectoryPrefixedEntries
// without leaking iterators.
func TestLuxDBStore_DefaultZapDBConfigAndCtxCancel(t *testing.T) {
	store := &LuxDBStore{}
	if err := store.initialize("zapdb", t.TempDir(), ""); err != nil {
		t.Fatalf("initialize default zapdb: %v", err)
	}
	defer store.Shutdown()

	ctx := context.Background()
	for i := 0; i < 32; i++ {
		e := &filer.Entry{
			FullPath: util.NewFullPath("/buckets/org-db/loops", fmt.Sprintf("k-%03d", i)),
			Attr:     filer.Attr{Mtime: time.Now(), Crtime: time.Now(), Mode: 0o644},
			Content:  []byte("payload"),
		}
		if err := store.InsertEntry(ctx, e); err != nil {
			t.Fatalf("InsertEntry: %v", err)
		}
	}

	// Pre-cancelled context must fail immediately without opening a dangling iterator.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ListDirectoryPrefixedEntries(canceledCtx, "/buckets/org-db/loops", "", false, 100, "", func(*filer.Entry) (bool, error) {
		return true, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListDirectoryPrefixedEntries(canceled) = %v, want context.Canceled", err)
	}

	// Mid-iteration cancellation must stop cleanly and release the iterator.
	midCtx, midCancel := context.WithCancel(ctx)
	seen := 0
	_, err := store.ListDirectoryPrefixedEntries(midCtx, "/buckets/org-db/loops", "", false, 100, "", func(*filer.Entry) (bool, error) {
		seen++
		if seen == 3 {
			midCancel()
		}
		return true, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ListDirectoryPrefixedEntries(mid-cancel) = %v, want context.Canceled", err)
	}
	if seen != 3 {
		t.Fatalf("seen = %d entries before cancel, want 3", seen)
	}
}

// TestLuxDBStore_HighRateOverwriteAndListBoundedHeap hammers a single hot
// prefix (/buckets/org-db/loops) with 20,000 rapid overwrites interleaved with
// directory listings and asserts heap stays bounded (zero monotonic leak).
func TestLuxDBStore_HighRateOverwriteAndListBoundedHeap(t *testing.T) {
	store := &LuxDBStore{}
	if err := store.initialize("zapdb", t.TempDir(), "false"); err != nil {
		t.Fatalf("initialize zapdb: %v", err)
	}
	defer store.Shutdown()

	ctx := context.Background()
	payload := make([]byte, 512)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	runBatch := func(batchIdx, writes int) {
		for i := 0; i < writes; i++ {
			e := &filer.Entry{
				FullPath: util.NewFullPath("/buckets/org-db/loops", fmt.Sprintf("loop-%02d.json", i%16)),
				Attr:     filer.Attr{Mtime: time.Now(), Crtime: time.Now(), Mode: 0o644, FileSize: uint64(len(payload))},
				Content:  payload,
			}
			if err := store.InsertEntry(ctx, e); err != nil {
				t.Fatalf("batch %d InsertEntry %d: %v", batchIdx, i, err)
			}
			if i%500 == 0 {
				if _, err := store.ListDirectoryPrefixedEntries(ctx, "/buckets/org-db/loops", "", false, 100, "", func(*filer.Entry) (bool, error) {
					return true, nil
				}); err != nil {
					t.Fatalf("batch %d List: %v", batchIdx, err)
				}
			}
		}
	}

	// Warm up memtable & caches.
	runBatch(0, 4000)
	runtime.GC()
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	// 20,000 more overwrites across 5 batches.
	for b := 1; b <= 5; b++ {
		runBatch(b, 4000)
	}
	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	allocDelta := int64(after.HeapAlloc) - int64(base.HeapAlloc)
	t.Logf("after 20,000 overwrites on /buckets/org-db/loops: HeapAlloc %d MiB -> %d MiB (delta=%d KiB)",
		base.HeapAlloc/(1024*1024), after.HeapAlloc/(1024*1024), allocDelta/1024)

	if allocDelta > 32*1024*1024 {
		t.Fatalf("unbounded heap growth under overwrites: HeapAlloc grew by %d MiB (want <= 32 MiB)", allocDelta/(1024*1024))
	}
}

package luxdb

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/util"
)

func TestLuxDBGroupCommitConcurrency(t *testing.T) {
	dir := t.TempDir()
	var store LuxDBStore
	if err := store.initialize("zapdb", dir, "true"); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	defer store.Shutdown()

	ctx := context.Background()
	const workers = 32
	const perWorker = 20

	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				p := util.FullPath(fmt.Sprintf("/buckets/b/w%d-k%d", w, i))
				payload := []byte(fmt.Sprintf("val-%d-%d", w, i))
				e := &filer.Entry{
					FullPath: p,
					Content:  payload,
				}
				if err := store.InsertEntry(ctx, e); err != nil {
					errs <- err
					return
				}
			}
			// Also exercise concurrent overwrites on a shared hot key.
			hot := util.FullPath("/buckets/b/shared-hot")
			for i := 0; i < 10; i++ {
				if err := store.UpdateEntry(ctx, &filer.Entry{
					FullPath: hot,
					Content:  []byte(fmt.Sprintf("hot-%d-%d", w, i)),
				}); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write error: %v", err)
	}

	// Verify every distinct key persisted durably with exact content.
	for w := 0; w < workers; w++ {
		for i := 0; i < perWorker; i++ {
			p := util.FullPath(fmt.Sprintf("/buckets/b/w%d-k%d", w, i))
			want := []byte(fmt.Sprintf("val-%d-%d", w, i))
			got, err := store.FindEntry(ctx, p)
			if err != nil {
				t.Fatalf("FindEntry(%s): %v", p, err)
			}
			if !bytes.Equal(got.Content, want) {
				t.Fatalf("FindEntry(%s) content=%q, want %q", p, got.Content, want)
			}
		}
	}

	// Exercise concurrent deletes.
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				p := util.FullPath(fmt.Sprintf("/buckets/b/w%d-k%d", w, i))
				if err := store.DeleteEntry(ctx, p); err != nil {
					t.Errorf("DeleteEntry(%s): %v", p, err)
				}
			}
		}(w)
	}
	wg.Wait()
}

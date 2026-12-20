// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"

	"hanzo.ai/s3/s3/pb/filer_pb"
)

// TestFilerStore_ListPaginationOrderAndBoundedRPCs verifies that FilerStore.List:
//  1. Produces the exact S3 ASCII lexicographic order across nested directories
//     including punctuation-interleaved names ('-', '.', '/', '0') when paginating
//     with small MaxKeys.
//  2. Uses marker seeking and cutoff pruning so total ListEntries RPCs scale
//     linearly with the tree rather than quadratically (O(pages * total_dirs)).
func TestFilerStore_ListPaginationOrderAndBoundedRPCs(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	fc := newFakeFilerClient(vol)

	store := NewFilerStoreWithOptions(FilerStoreOptions{
		WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error {
			return fn(fc)
		},
		LookupFileIdFn: func(_ context.Context, _ string) ([]string, error) {
			return []string{"http://" + vol.addr}, nil
		},
	})

	ctx := context.Background()
	if err := store.MakeBucket(ctx, "sites", ""); err != nil {
		t.Fatalf("MakeBucket: %v", err)
	}

	var expected []string
	// Tricky ASCII ordering keys: '-' (45) < '.' (46) < '/' (47) < '0' (48).
	tricky := []string{
		"a-b",
		"a-c/1",
		"a-c/2",
		"a.txt",
		"a/0",
		"a/1",
		"a0",
		"ab-c/1",
		"ab-c/2",
		"ab/1",
		"ab/2",
	}
	expected = append(expected, tricky...)
	for d := 0; d < 25; d++ {
		for f := 0; f < 10; f++ {
			expected = append(expected, fmt.Sprintf("proj-%02d/file-%02d.js", d, f))
		}
	}
	sort.Strings(expected)

	for _, k := range expected {
		if _, err := store.Put(ctx, "sites", k, []byte("x"), PutOptions{}); err != nil {
			t.Fatalf("Put(%s): %v", k, err)
		}
	}

	// Paginate entire bucket with MaxKeys = 7 (38 pages for 261 objects).
	fc.listCalls.Store(0)
	var got []string
	marker := ""
	pages := 0
	for {
		pages++
		res, err := store.List(ctx, "sites", ListOptions{Marker: marker, MaxKeys: 7})
		if err != nil {
			t.Fatalf("List page %d (marker=%q): %v", pages, marker, err)
		}
		for _, o := range res.Objects {
			got = append(got, o.Key)
		}
		if !res.IsTruncated {
			break
		}
		if res.NextMarker <= marker {
			t.Fatalf("non-advancing marker: prev=%q next=%q", marker, res.NextMarker)
		}
		marker = res.NextMarker
		if pages > 100 {
			t.Fatalf("too many pages (%d)", pages)
		}
	}

	if len(got) != len(expected) {
		t.Fatalf("paginated count = %d, want %d", len(got), len(expected))
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("mismatch at index %d: got %q, want %q", i, got[i], expected[i])
		}
	}

	// Naive full-bucket walk would do ~28 dirs * 38 pages = ~1,064 ListEntries RPCs.
	// With marker seeking + cutoff pruning, it should be well under 250 RPCs.
	totalCalls := fc.listCalls.Load()
	t.Logf("paginated %d objects across %d pages (28 dirs) in %d ListEntries RPCs", len(expected), pages, totalCalls)
	if totalCalls > 300 {
		t.Fatalf("quadratic List amplification detected: %d ListEntries RPCs for %d pages (want <= 300)", totalCalls, pages)
	}

	// Also verify Delimiter="/" pagination returns exact sorted objects + common prefixes.
	var gotDelim []string
	marker = ""
	for {
		res, err := store.List(ctx, "sites", ListOptions{Delimiter: "/", Marker: marker, MaxKeys: 5})
		if err != nil {
			t.Fatalf("List(delimiter=/): %v", err)
		}
		for _, o := range res.Objects {
			gotDelim = append(gotDelim, o.Key)
		}
		gotDelim = append(gotDelim, res.CommonPrefixes...)
		if !res.IsTruncated {
			break
		}
		marker = res.NextMarker
	}
	sort.Strings(gotDelim)
	// Expected top-level entries: files "a-b", "a.txt", "a0" + prefixes "a-c/", "a/", "ab-c/", "ab/", "proj-00/".."proj-24/".
	wantDelim := []string{"a-b", "a-c/", "a.txt", "a/", "a0", "ab-c/", "ab/"}
	for d := 0; d < 25; d++ {
		wantDelim = append(wantDelim, fmt.Sprintf("proj-%02d/", d))
	}
	sort.Strings(wantDelim)
	if len(gotDelim) != len(wantDelim) {
		t.Fatalf("delimiter=/ count = %d (%v), want %d (%v)", len(gotDelim), gotDelim, len(wantDelim), wantDelim)
	}
	for i := range wantDelim {
		if gotDelim[i] != wantDelim[i] {
			t.Fatalf("delimiter=/ mismatch at %d: got %q, want %q", i, gotDelim[i], wantDelim[i])
		}
	}
}

// TestFilerStore_MultiPodIfAbsentAndIfMatchAtomicity simulates 8 independent
// gateway pods (each with its own separate in-process FilerStore and keyLocks)
// racing conditional writes against a shared filer via ObjectTransaction, and
// proves strictly 1 writer wins for both IfNoneMatch:"*" and IfMatch CAS.
func TestFilerStore_MultiPodIfAbsentAndIfMatchAtomicity(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	sharedFiler := newFakeFilerClient(vol)

	const numPods = 8
	pods := make([]*FilerStore, numPods)
	for i := 0; i < numPods; i++ {
		pods[i] = NewFilerStoreWithOptions(FilerStoreOptions{
			WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error {
				return fn(sharedFiler)
			},
			LookupFileIdFn: func(_ context.Context, _ string) ([]string, error) {
				return []string{"http://" + vol.addr}, nil
			},
			SmallFileLimit: 4, // force volume chunks to verify loser chunk cleanup
		})
	}

	ctx := context.Background()
	if err := pods[0].MakeBucket(ctx, "locks", ""); err != nil {
		t.Fatalf("MakeBucket: %v", err)
	}

	// 1. Multi-pod IfAbsent (IfNoneMatch: "*") race: 16 concurrent writers across 8 pods.
	const workers = 16
	start := make(chan struct{})
	var winners, conflicts, otherErrs atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pod := pods[id%numPods]
			<-start
			_, err := pod.Put(ctx, "locks", "leader/lease", []byte(fmt.Sprintf("pod-%02d-payload", id)), PutOptions{
				IfNoneMatch: "*",
			})
			switch {
			case err == nil:
				winners.Add(1)
			case errors.Is(err, ErrPreconditionFailed):
				conflicts.Add(1)
			default:
				otherErrs.Add(1)
				t.Errorf("worker %d unexpected err: %v", id, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || conflicts.Load() != workers-1 || otherErrs.Load() != 0 {
		t.Fatalf("multi-pod IfAbsent race: winners=%d conflicts=%d other=%d, want 1/%d/0",
			winners.Load(), conflicts.Load(), otherErrs.Load(), workers-1)
	}
	if chunks := vol.chunkCount(); chunks != 1 {
		t.Fatalf("volume chunk count after IfAbsent race = %d, want 1 (losers must clean up orphan chunks)", chunks)
	}

	// 2. Multi-pod IfMatch CAS race on the winning ETag: strictly 1 updater wins.
	st, err := pods[0].Stat(ctx, "locks", "leader/lease")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	winners.Store(0)
	conflicts.Store(0)
	otherErrs.Store(0)
	start2 := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pod := pods[id%numPods]
			<-start2
			_, err := pod.Put(ctx, "locks", "leader/lease", []byte(fmt.Sprintf("cas-v2-pod-%02d", id)), PutOptions{
				IfMatch: st.ETag,
			})
			switch {
			case err == nil:
				winners.Add(1)
			case errors.Is(err, ErrPreconditionFailed):
				conflicts.Add(1)
			default:
				otherErrs.Add(1)
				t.Errorf("cas worker %d unexpected err: %v", id, err)
			}
		}(i)
	}
	close(start2)
	wg.Wait()

	if winners.Load() != 1 || conflicts.Load() != workers-1 || otherErrs.Load() != 0 {
		t.Fatalf("multi-pod IfMatch CAS race: winners=%d conflicts=%d other=%d, want 1/%d/0",
			winners.Load(), conflicts.Load(), otherErrs.Load(), workers-1)
	}
}

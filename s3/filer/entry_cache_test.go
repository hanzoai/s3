// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package filer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"sync"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/util"
)

func TestCoherentEntryCache_CoherenceAndCloneIsolation(t *testing.T) {
	c := newCoherentEntryCache()
	p := util.FullPath("/buckets/test/obj1")
	ent := &Entry{
		FullPath: p,
		Content:  []byte("hello"),
		Extended: map[string][]byte{"ETag": []byte(`"abc"`)},
	}
	c.Put(p, ent)

	// Mutate caller's Extended map after Put — cached copy must be isolated.
	ent.Extended["ETag"] = []byte(`"mutated"`)

	got, ok := c.Get(p)
	if !ok {
		t.Fatalf("expected cache hit")
	}
	if string(got.Extended["ETag"]) != `"abc"` {
		t.Fatalf("cache was mutated by caller: got %q", string(got.Extended["ETag"]))
	}

	// Mutate returned Extended map — cached copy must still be isolated.
	got.Extended["ETag"] = []byte(`"mutated2"`)
	got2, ok := c.Get(p)
	if !ok || string(got2.Extended["ETag"]) != `"abc"` {
		t.Fatalf("cache was mutated via Get: got %q", string(got2.Extended["ETag"]))
	}

	// TTL entries must bypass cache and evict any prior cached value.
	c.Put(p, &Entry{FullPath: p, Attr: Attr{TtlSec: 60}})
	if _, ok := c.Get(p); ok {
		t.Fatalf("expected TTL entry to evict and bypass cache")
	}

	// Delete & Clear.
	c.Put(p, &Entry{FullPath: p, Content: []byte("v2")})
	c.Delete(p)
	if _, ok := c.Get(p); ok {
		t.Fatalf("expected miss after Delete")
	}
	c.Put(p, &Entry{FullPath: p, Content: []byte("v3")})
	c.Clear()
	if _, ok := c.Get(p); ok {
		t.Fatalf("expected miss after Clear")
	}

	// Concurrent stress under -race.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				path := util.FullPath(fmt.Sprintf("/buckets/b/k%d", (id*17+i)%128))
				c.Put(path, &Entry{
					FullPath: path,
					Content:  []byte("payload"),
					Extended: map[string][]byte{"X": []byte("1")},
				})
				if e, ok := c.Get(path); ok {
					e.Extended["X"] = []byte("local-mutate")
				}
				if i%7 == 0 {
					c.Delete(path)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestCoherentEntryCache_GetWithGenPutIfGenPreventsStaleFill(t *testing.T) {
	c := newCoherentEntryCache()
	p := util.FullPath("/buckets/org-db/loops/cron")

	_, gen, ok := c.GetWithGen(p)
	if ok {
		t.Fatal("expected initial cache miss")
	}

	// Simulate a concurrent remote invalidation (Delete) racing with a store read.
	c.Delete(p)

	// Stale read-through fill using pre-invalidation gen must be ignored.
	c.PutIfGen(p, &Entry{FullPath: p, Content: []byte("stale-v1")}, gen)
	if _, hit := c.Get(p); hit {
		t.Fatal("stale PutIfGen must not repopulate cache after concurrent invalidation")
	}

	// Fresh read with current gen succeeds.
	_, gen2, _ := c.GetWithGen(p)
	c.PutIfGen(p, &Entry{FullPath: p, Content: []byte("fresh-v2")}, gen2)
	got, hit := c.Get(p)
	if !hit || string(got.Content) != "fresh-v2" {
		t.Fatalf("expected fresh-v2 hit, got hit=%v content=%q", hit, string(got.Content))
	}
}

type memEntryCacheTestStore struct {
	mu      sync.RWMutex
	entries map[util.FullPath]*Entry
}

func newMemEntryCacheTestStore() *memEntryCacheTestStore {
	return &memEntryCacheTestStore{entries: make(map[util.FullPath]*Entry)}
}

func (s *memEntryCacheTestStore) GetName() string                              { return "mem-test" }
func (s *memEntryCacheTestStore) Initialize(util.Configuration, string) error  { return nil }
func (s *memEntryCacheTestStore) InsertEntry(_ context.Context, e *Entry) error {
	s.mu.Lock()
	s.entries[e.FullPath] = e.ShallowClone()
	s.mu.Unlock()
	return nil
}
func (s *memEntryCacheTestStore) UpdateEntry(ctx context.Context, e *Entry) error {
	return s.InsertEntry(ctx, e)
}
func (s *memEntryCacheTestStore) FindEntry(_ context.Context, p util.FullPath) (*Entry, error) {
	s.mu.RLock()
	e, ok := s.entries[p]
	s.mu.RUnlock()
	if !ok {
		return nil, filer_pb.ErrNotFound
	}
	return e.ShallowClone(), nil
}
func (s *memEntryCacheTestStore) DeleteEntry(_ context.Context, p util.FullPath) error {
	s.mu.Lock()
	delete(s.entries, p)
	s.mu.Unlock()
	return nil
}
func (s *memEntryCacheTestStore) DeleteFolderChildren(_ context.Context, p util.FullPath) error {
	s.mu.Lock()
	prefix := string(p) + "/"
	for k := range s.entries {
		if len(k) > len(prefix) && string(k)[:len(prefix)] == prefix {
			delete(s.entries, k)
		}
	}
	s.mu.Unlock()
	return nil
}
func (s *memEntryCacheTestStore) ListDirectoryEntries(context.Context, util.FullPath, string, bool, int64, ListEachEntryFunc) (string, error) {
	return "", nil
}
func (s *memEntryCacheTestStore) ListDirectoryPrefixedEntries(context.Context, util.FullPath, string, bool, int64, string, ListEachEntryFunc) (string, error) {
	return "", nil
}
func (s *memEntryCacheTestStore) BeginTransaction(ctx context.Context) (context.Context, error) {
	return ctx, nil
}
func (s *memEntryCacheTestStore) CommitTransaction(context.Context) error     { return nil }
func (s *memEntryCacheTestStore) RollbackTransaction(context.Context) error   { return nil }
func (s *memEntryCacheTestStore) KvPut(context.Context, []byte, []byte) error { return nil }
func (s *memEntryCacheTestStore) KvGet(context.Context, []byte) ([]byte, error) {
	return nil, ErrKvNotFound
}
func (s *memEntryCacheTestStore) KvDelete(context.Context, []byte) error { return nil }
func (s *memEntryCacheTestStore) Shutdown()                              {}
func (s *memEntryCacheTestStore) OnBucketCreation(string)                {}
func (s *memEntryCacheTestStore) OnBucketDeletion(string)                {}
func (s *memEntryCacheTestStore) CanDropWholeBucket() bool               { return false }

// TestFiler_EntryCacheInvalidatedOnRemoteMetadataEvent verifies that when a
// peer filer replicates an overwrite, delete, or directory/bucket mutation via
// ReplayWithTracker + onMetadataChangeEvent, the local Filer's entryCache,
// knownDirs, and BucketMutationGen are immediately invalidated so hot keys
// never stay permanently pinned to a stale cached version.
func TestFiler_EntryCacheInvalidatedOnRemoteMetadataEvent(t *testing.T) {
	ctx := context.Background()
	store := newMemEntryCacheTestStore()
	f := &Filer{
		DirBucketsPath: "/buckets",
		Store:          NewFilerStoreWrapper(store),
		entryCache:     newCoherentEntryCache(),
	}
	f.knownDirs.Store(&sync.Map{})

	p := util.FullPath("/buckets/org-db/loops/cron")
	t1 := time.Now().Add(-2 * time.Second).Truncate(time.Second)
	v1 := &Entry{
		FullPath: p,
		Attr:     Attr{Mtime: t1, Crtime: t1, Mode: 0644, FileSize: 2},
		Content:  []byte("v1"),
		Extended: map[string][]byte{"ETag": []byte("etag-v1")},
	}
	if err := store.InsertEntry(ctx, v1); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	// Warm f.entryCache with v1 via FindEntry.
	got1, err := f.FindEntry(ctx, p)
	if err != nil || string(got1.Content) != "v1" {
		t.Fatalf("FindEntry v1 = (%v, %v), want v1", got1, err)
	}

	// Peer replicates overwrite v1 -> v2 via ReplayWithTracker + onMetadataChangeEvent.
	t2 := time.Now().Truncate(time.Second)
	v2Pb := &filer_pb.Entry{
		Name:    "cron",
		Content: []byte("v2"),
		Attributes: &filer_pb.FuseAttributes{
			Mtime:    t2.Unix(),
			Crtime:   t1.Unix(),
			FileMode: 0644,
			FileSize: 2,
		},
		Extended: map[string][]byte{"ETag": []byte("etag-v2")},
	}
	overwriteEvent := &filer_pb.SubscribeMetadataResponse{
		Directory: "/buckets/org-db/loops",
		TsNs:      time.Now().UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: v1.ToProtoEntry(),
			NewEntry: v2Pb,
		},
	}
	tracker := NewReplayTracker()
	if err := ReplayWithTracker(f.Store, overwriteEvent, tracker); err != nil {
		t.Fatalf("ReplayWithTracker overwrite: %v", err)
	}
	f.onMetadataChangeEvent(overwriteEvent)

	got2, err := f.FindEntry(ctx, p)
	if err != nil {
		t.Fatalf("FindEntry after remote overwrite: %v", err)
	}
	if string(got2.Content) != "v2" || string(got2.Extended["ETag"]) != "etag-v2" {
		t.Fatalf("FindEntry returned stale cached entry after peer replay: content=%q etag=%q", string(got2.Content), string(got2.Extended["ETag"]))
	}

	// Peer replicates delete of p -> FindEntry must return ErrNotFound.
	deleteEvent := &filer_pb.SubscribeMetadataResponse{
		Directory: "/buckets/org-db/loops",
		TsNs:      time.Now().Add(time.Millisecond).UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: v2Pb,
		},
	}
	if err := ReplayWithTracker(f.Store, deleteEvent, tracker); err != nil {
		t.Fatalf("ReplayWithTracker delete: %v", err)
	}
	f.onMetadataChangeEvent(deleteEvent)

	if _, err := f.FindEntry(ctx, p); !errors.Is(err, filer_pb.ErrNotFound) {
		t.Fatalf("FindEntry after remote delete err = %v, want ErrNotFound", err)
	}

	// Peer replicates bucket directory deletion -> BucketMutationGen advances
	// and knownDirs + entryCache are cleared.
	genBefore := BucketMutationGen()
	f.markKnownDir("/buckets/org-db")
	f.onMetadataChangeEvent(&filer_pb.SubscribeMetadataResponse{
		Directory: "/buckets",
		TsNs:      time.Now().Add(2 * time.Millisecond).UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: &filer_pb.Entry{
				Name:        "org-db",
				IsDirectory: true,
				Attributes:  &filer_pb.FuseAttributes{FileMode: uint32(os.ModeDir | 0755)},
			},
		},
	})
	if BucketMutationGen() <= genBefore {
		t.Fatalf("expected BucketMutationGen to advance on remote bucket deletion")
	}
	if _, stillKnown := f.knownDirs.Load().Load("/buckets/org-db"); stillKnown {
		t.Fatalf("expected knownDirs to be invalidated on remote directory deletion")
	}
}

func TestDefaultEntryCacheBytes_RespectsMemoryLimit(t *testing.T) {
	if got := defaultEntryCacheBytes(math.MaxInt64); got != entryCacheMaxBytes {
		t.Fatalf("unlimited: got %d, want %d", got, entryCacheMaxBytes)
	}
	if got := defaultEntryCacheBytes(512 << 20); got != 16<<20 {
		t.Fatalf("512MiB: got %d, want %d", got, 16<<20)
	}
	if got := defaultEntryCacheBytes(2 << 30); got != entryCacheMaxBytes {
		t.Fatalf("2GiB: got %d, want %d", got, entryCacheMaxBytes)
	}
	prev := debug.SetMemoryLimit(512 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	c := newCoherentEntryCache()
	var total int64
	for i := range c.shards {
		total += c.shards[i].maxBytes
	}
	if total != 16<<20 {
		t.Fatalf("newCoherentEntryCache under 512MiB limit: total=%d, want %d", total, 16<<20)
	}
}

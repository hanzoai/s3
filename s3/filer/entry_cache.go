// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package filer

import (
	"container/list"
	"math"
	"runtime/debug"
	"sync"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/util"
)

const (
	entryCacheShards     = 16
	entryCacheMaxBytes   = 32 << 20 // 32 MiB bounded coherent entry cache
	entryCacheMinBytes   = 4 << 20  // 4 MiB floor under tight GOMEMLIMIT
	entryCacheMaxEntries = 8192
	entryCacheMaxInline  = 64 << 10 // cache entries with <= 64 KiB inline content
)

func defaultEntryCacheBytes(memLimit int64) int64 {
	if memLimit <= 0 || memLimit == math.MaxInt64 {
		return entryCacheMaxBytes
	}
	budget := memLimit / 32
	if budget < entryCacheMinBytes {
		return entryCacheMinBytes
	}
	if budget > entryCacheMaxBytes {
		return entryCacheMaxBytes
	}
	return budget
}

// coherentEntryCache is a bounded, sharded LRU metadata/inline-content cache
// owned by a Filer instance. Every write, update, delete, folder deletion,
// store swap, and peer notification immediately updates or invalidates the
// affected path so reads never observe stale metadata.
type coherentEntryCache struct {
	shards [entryCacheShards]entryCacheShard
}

type entryCacheShard struct {
	mu         sync.Mutex
	gen        uint64
	maxBytes   int64
	maxEntries int
	curBytes   int64
	items      map[util.FullPath]*list.Element
	lru        *list.List
}

type entryCacheItem struct {
	path  util.FullPath
	entry *Entry
	bytes int64
}

func newCoherentEntryCache() *coherentEntryCache {
	return newCoherentEntryCacheWithBytes(defaultEntryCacheBytes(debug.SetMemoryLimit(-1)))
}

func newCoherentEntryCacheWithBytes(totalBytes int64) *coherentEntryCache {
	c := &coherentEntryCache{}
	perBytes := totalBytes / entryCacheShards
	if perBytes < 64<<10 {
		perBytes = 64 << 10
	}
	perEntries := entryCacheMaxEntries / entryCacheShards
	for i := range c.shards {
		c.shards[i] = entryCacheShard{
			maxBytes:   perBytes,
			maxEntries: perEntries,
			items:      make(map[util.FullPath]*list.Element, 64),
			lru:        list.New(),
		}
	}
	return c
}

func (c *coherentEntryCache) shard(p util.FullPath) *entryCacheShard {
	var h uint32 = 2166136261
	for i := 0; i < len(p); i++ {
		h ^= uint32(p[i])
		h *= 16777619
	}
	return &c.shards[h&(entryCacheShards-1)]
}

func cloneCachedEntry(e *Entry) *Entry {
	if e == nil {
		return nil
	}
	cp := e.ShallowClone()
	if len(e.Extended) > 0 {
		ext := make(map[string][]byte, len(e.Extended))
		for k, v := range e.Extended {
			ext[k] = v
		}
		cp.Extended = ext
	}
	if len(e.Chunks) > 0 {
		ch := make([]*filer_pb.FileChunk, len(e.Chunks))
		copy(ch, e.Chunks)
		cp.Chunks = ch
	}
	return cp
}

func estimateEntryBytes(e *Entry) int64 {
	sz := int64(256 + len(e.FullPath) + len(e.Content) + len(e.Chunks)*96)
	for k, v := range e.Extended {
		sz += int64(len(k) + len(v) + 16)
	}
	return sz
}

func (c *coherentEntryCache) Get(p util.FullPath) (*Entry, bool) {
	e, _, ok := c.GetWithGen(p)
	return e, ok
}

// GetWithGen looks up p and also returns the shard's mutation generation.
// Callers filling the cache after a miss pass that generation to PutIfGen so a
// concurrent write or peer invalidation cannot be overwritten by a stale read.
func (c *coherentEntryCache) GetWithGen(p util.FullPath) (*Entry, uint64, bool) {
	if c == nil || p == "" {
		return nil, 0, false
	}
	s := c.shard(p)
	s.mu.Lock()
	gen := s.gen
	el, ok := s.items[p]
	if !ok {
		s.mu.Unlock()
		return nil, gen, false
	}
	s.lru.MoveToFront(el)
	cp := cloneCachedEntry(el.Value.(*entryCacheItem).entry)
	s.mu.Unlock()
	return cp, gen, true
}

func (c *coherentEntryCache) Put(p util.FullPath, e *Entry) {
	if c == nil || p == "" || e == nil {
		return
	}
	if e.TtlSec > 0 || len(e.Content) > entryCacheMaxInline {
		c.Delete(p)
		return
	}
	snap := cloneCachedEntry(e)
	sz := estimateEntryBytes(snap)
	s := c.shard(p)
	s.mu.Lock()
	s.gen++
	c.putLocked(s, p, snap, sz)
	s.mu.Unlock()
}

// PutIfGen inserts a read-through entry only if no mutation or invalidation
// touched the shard since expectedGen was observed by GetWithGen.
func (c *coherentEntryCache) PutIfGen(p util.FullPath, e *Entry, expectedGen uint64) {
	if c == nil || p == "" || e == nil {
		return
	}
	if e.TtlSec > 0 || len(e.Content) > entryCacheMaxInline {
		return
	}
	snap := cloneCachedEntry(e)
	sz := estimateEntryBytes(snap)
	s := c.shard(p)
	s.mu.Lock()
	if s.gen == expectedGen {
		c.putLocked(s, p, snap, sz)
	}
	s.mu.Unlock()
}

func (c *coherentEntryCache) putLocked(s *entryCacheShard, p util.FullPath, snap *Entry, sz int64) {
	if el, ok := s.items[p]; ok {
		old := el.Value.(*entryCacheItem)
		s.curBytes -= old.bytes
		old.entry = snap
		old.bytes = sz
		s.curBytes += sz
		s.lru.MoveToFront(el)
	} else {
		el := s.lru.PushFront(&entryCacheItem{path: p, entry: snap, bytes: sz})
		s.items[p] = el
		s.curBytes += sz
	}
	for (s.curBytes > s.maxBytes || s.lru.Len() > s.maxEntries) && s.lru.Len() > 0 {
		oldest := s.lru.Back()
		old := oldest.Value.(*entryCacheItem)
		delete(s.items, old.path)
		s.curBytes -= old.bytes
		s.lru.Remove(oldest)
	}
}

func (c *coherentEntryCache) Delete(p util.FullPath) {
	if c == nil || p == "" {
		return
	}
	s := c.shard(p)
	s.mu.Lock()
	s.gen++
	if el, ok := s.items[p]; ok {
		old := el.Value.(*entryCacheItem)
		delete(s.items, p)
		s.curBytes -= old.bytes
		s.lru.Remove(el)
	}
	s.mu.Unlock()
}

func (c *coherentEntryCache) Clear() {
	if c == nil {
		return
	}
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		s.gen++
		s.items = make(map[util.FullPath]*list.Element, 64)
		s.lru.Init()
		s.curBytes = 0
		s.mu.Unlock()
	}
}

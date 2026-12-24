// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"container/list"
	"math"
	"runtime/debug"
	"sync"
)

const (
	chunkCacheShards    = 16
	chunkCacheMaxBytes  = 384 << 20 // 384 MiB bounded immutable FID cache
	chunkCacheMinBytes  = 8 << 20   // 8 MiB floor under tight GOMEMLIMIT
	chunkCacheMaxSingle = 8 << 20   // cache chunks <= 8 MiB
)

// defaultChunkCacheBytes scales the immutable FID cache ceiling to GOMEMLIMIT
// so a constrained container (e.g. GOMEMLIMIT=512MiB) cannot pin 384 MiB of
// cached chunks and drive the Go GC into a continuous mark-worker CPU storm.
func defaultChunkCacheBytes(memLimit int64) int64 {
	if memLimit <= 0 || memLimit == math.MaxInt64 {
		return chunkCacheMaxBytes
	}
	budget := memLimit / 8
	if budget < chunkCacheMinBytes {
		return chunkCacheMinBytes
	}
	if budget > chunkCacheMaxBytes {
		return chunkCacheMaxBytes
	}
	return budget
}

// fidChunkCache is a bounded, sharded LRU cache for immutable volume chunk
// payloads keyed by volume file ID ("volumeId,needleId_cookie"). Because volume
// FIDs are strictly write-once (overwrites always allocate a new FID), cached
// slices can never go stale.
type fidChunkCache struct {
	maxSingle int64
	shards    [chunkCacheShards]chunkCacheShard
}

type chunkCacheShard struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	items    map[string]*list.Element
	lru      *list.List
}

type chunkCacheEntry struct {
	fid  string
	data []byte
}

func newFidChunkCache(totalBytes int64) *fidChunkCache {
	if totalBytes <= 0 {
		totalBytes = defaultChunkCacheBytes(debug.SetMemoryLimit(-1))
	}
	perShard := totalBytes / chunkCacheShards
	if perShard < 64<<10 {
		perShard = 64 << 10
	}
	maxSingle := int64(chunkCacheMaxSingle)
	if perShard < maxSingle {
		maxSingle = perShard
	}
	c := &fidChunkCache{maxSingle: maxSingle}
	for i := range c.shards {
		c.shards[i] = chunkCacheShard{
			maxBytes: perShard,
			items:    make(map[string]*list.Element, 64),
			lru:      list.New(),
		}
	}
	return c
}

func (c *fidChunkCache) shard(fid string) *chunkCacheShard {
	var h uint32 = 2166136261
	for i := 0; i < len(fid); i++ {
		h ^= uint32(fid[i])
		h *= 16777619
	}
	return &c.shards[h&(chunkCacheShards-1)]
}

func (c *fidChunkCache) Get(fid string) ([]byte, bool) {
	if c == nil || fid == "" {
		return nil, false
	}
	s := c.shard(fid)
	s.mu.Lock()
	el, ok := s.items[fid]
	if !ok {
		s.mu.Unlock()
		return nil, false
	}
	s.lru.MoveToFront(el)
	data := el.Value.(*chunkCacheEntry).data
	s.mu.Unlock()
	return data, true
}

func (c *fidChunkCache) Put(fid string, data []byte) {
	if c == nil || fid == "" || len(data) == 0 || int64(len(data)) > c.maxSingle {
		return
	}
	s := c.shard(fid)
	sz := int64(len(data))
	s.mu.Lock()
	if el, ok := s.items[fid]; ok {
		s.lru.MoveToFront(el)
		s.mu.Unlock()
		return
	}
	for s.curBytes+sz > s.maxBytes && s.lru.Len() > 0 {
		oldest := s.lru.Back()
		ent := oldest.Value.(*chunkCacheEntry)
		delete(s.items, ent.fid)
		s.curBytes -= int64(len(ent.data))
		s.lru.Remove(oldest)
	}
	if sz <= s.maxBytes {
		el := s.lru.PushFront(&chunkCacheEntry{fid: fid, data: data})
		s.items[fid] = el
		s.curBytes += sz
	}
	s.mu.Unlock()
}

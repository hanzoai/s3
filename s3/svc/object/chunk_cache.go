// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"container/list"
	"sync"
)

const (
	chunkCacheShards    = 16
	chunkCacheMaxBytes  = 384 << 20 // 384 MiB bounded immutable FID cache
	chunkCacheMaxSingle = 8 << 20   // cache chunks <= 8 MiB
)

// fidChunkCache is a bounded, sharded LRU cache for immutable volume chunk
// payloads keyed by volume file ID ("volumeId,needleId_cookie"). Because volume
// FIDs are strictly write-once (overwrites always allocate a new FID), cached
// slices can never go stale.
type fidChunkCache struct {
	shards [chunkCacheShards]chunkCacheShard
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
		totalBytes = chunkCacheMaxBytes
	}
	perShard := totalBytes / chunkCacheShards
	if perShard < chunkCacheMaxSingle {
		perShard = chunkCacheMaxSingle
	}
	c := &fidChunkCache{}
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
	if c == nil || fid == "" || len(data) == 0 || len(data) > chunkCacheMaxSingle {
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

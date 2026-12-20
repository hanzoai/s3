// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package filer

import (
	"fmt"
	"sync"
	"testing"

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

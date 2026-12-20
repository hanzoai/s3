// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
)

func TestFidChunkCache_PutGetEvictAndConcurrent(t *testing.T) {
	c := newFidChunkCache(chunkCacheMaxSingle * chunkCacheShards) // 8 MiB per shard
	dataA := bytes.Repeat([]byte("a"), 64*1024)
	c.Put("1,00001_aaaaaaaa", dataA)
	got, ok := c.Get("1,00001_aaaaaaaa")
	if !ok || !bytes.Equal(got, dataA) {
		t.Fatalf("expected cache hit for fid A")
	}

	// Oversized chunks (> chunkCacheMaxSingle) must not be cached.
	big := make([]byte, chunkCacheMaxSingle+1)
	c.Put("1,00002_bbbbbbbb", big)
	if _, ok := c.Get("1,00002_bbbbbbbb"); ok {
		t.Fatalf("expected oversized chunk to be skipped")
	}

	// Concurrent readers/writers under -race.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte(id)}, 4096)
			for i := 0; i < 200; i++ {
				fid := fmt.Sprintf("1,%05d_%08x", (id*31+i)%64, id)
				c.Put(fid, payload)
				if b, ok := c.Get(fid); ok && len(b) != 4096 {
					t.Errorf("corrupt cached chunk len=%d", len(b))
				}
			}
		}(g)
	}
	wg.Wait()
}

type fakeLaneConn struct {
	id     int
	calls  atomic.Int64
	delay  time.Duration
	closed atomic.Bool
}

func (f *fakeLaneConn) Call(env []byte) (rpc.Response, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return rpc.Response{Status: rpc.StatusOK, Body: env}, nil
}
func (f *fakeLaneConn) CallContext(_ context.Context, env []byte) (rpc.Response, error) {
	return f.Call(env)
}
func (f *fakeLaneConn) OpenStream(uint32, []byte) (transport.Stream, error) { return nil, nil }
func (f *fakeLaneConn) NextPromiseID() uint32                               { return 1 }
func (f *fakeLaneConn) IsClosed() bool                                      { return f.closed.Load() }
func (f *fakeLaneConn) Close() error                                        { f.closed.Store(true); return nil }
func (f *fakeLaneConn) TLS() *tls.ConnectionState                           { return nil }

func TestAdaptiveStripedConn_PinsSingleStreamAndStripesConcurrent(t *testing.T) {
	lanes := []*fakeLaneConn{{id: 0}, {id: 1}, {id: 2}, {id: 3}}
	raw := make([]transport.Conn, len(lanes))
	for i, l := range lanes {
		raw[i] = l
	}
	sc := &adaptiveStripedConn{lanes: raw}

	// Sequential C=1 calls must all stay on lane 0 (hot TCP CWND).
	for i := 0; i < 20; i++ {
		if _, err := sc.Call([]byte("ok")); err != nil {
			t.Fatalf("seq call %d: %v", i, err)
		}
	}
	if lanes[0].calls.Load() != 20 {
		t.Fatalf("expected all 20 sequential calls on lane 0, got %d", lanes[0].calls.Load())
	}
	for i := 1; i < len(lanes); i++ {
		if lanes[i].calls.Load() != 0 {
			t.Fatalf("expected 0 sequential calls on lane %d, got %d", i, lanes[i].calls.Load())
		}
	}

	// Concurrent C=16 calls must stripe across multiple lanes.
	for _, l := range lanes {
		l.delay = 5 * time.Millisecond
	}
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				_, _ = sc.Call([]byte("ok"))
			}
		}()
	}
	wg.Wait()
	used := 0
	for _, l := range lanes {
		if l.calls.Load() > 0 {
			used++
		}
	}
	if used < 3 {
		t.Fatalf("expected concurrent calls to stripe across lanes, only %d used", used)
	}
	if err := sc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !sc.IsClosed() {
		t.Fatalf("expected IsClosed() == true after Close()")
	}
}

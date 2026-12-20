// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"sync/atomic"

	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
)

// adaptiveStripedConn stripes unary RPCs across multiple independent Pure-PQ
// TLS 1.3 / TCP lanes while keeping sequential single-stream traffic (C=1)
// pinned to lane 0 so TCP congestion windows (cwnd) and TLS cipher state stay
// hot. Under concurrency (inflight >= 2), calls round-robin across all live
// lanes to saturate multi-core AES-GCM and NIC RSS queues without head-of-line
// blocking.
type adaptiveStripedConn struct {
	lanes     []transport.Conn
	_         [40]byte
	inflight  atomic.Int32
	_         [60]byte
	promiseID atomic.Uint32
	_         [60]byte
	rr        atomic.Uint64
	_         [56]byte
	streamRR  atomic.Uint64
	_         [56]byte
	closed    atomic.Bool
	closeOnce sync.Once
}

func dialAdaptiveStriped(lanes int, dialOne func() (transport.Conn, error)) (transport.Conn, error) {
	if lanes <= 1 {
		return dialOne()
	}
	conns := make([]transport.Conn, lanes)
	errs := make([]error, lanes)
	var wg sync.WaitGroup
	wg.Add(lanes)
	for i := 0; i < lanes; i++ {
		go func(i int) {
			defer wg.Done()
			conns[i], errs[i] = dialOne()
		}(i)
	}
	wg.Wait()

	var firstErr error
	for _, err := range errs {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
		return nil, firstErr
	}
	return &adaptiveStripedConn{lanes: conns}, nil
}

func (s *adaptiveStripedConn) acquireLane() (transport.Conn, error) {
	if s.closed.Load() {
		return nil, transport.ErrClosed
	}
	in := s.inflight.Add(1)
	if in == 1 {
		if c := s.lanes[0]; !c.IsClosed() {
			return c, nil
		}
	}
	n := uint64(len(s.lanes))
	start := s.rr.Add(1) % n
	for i := uint64(0); i < n; i++ {
		if c := s.lanes[(start+i)%n]; !c.IsClosed() {
			return c, nil
		}
	}
	s.inflight.Add(-1)
	return nil, transport.ErrClosed
}

func (s *adaptiveStripedConn) Call(envelope []byte) (rpc.Response, error) {
	lane, err := s.acquireLane()
	if err != nil {
		return rpc.Response{}, err
	}
	defer s.inflight.Add(-1)
	return lane.Call(envelope)
}

func (s *adaptiveStripedConn) CallContext(ctx context.Context, envelope []byte) (rpc.Response, error) {
	lane, err := s.acquireLane()
	if err != nil {
		return rpc.Response{}, err
	}
	defer s.inflight.Add(-1)
	return lane.CallContext(ctx, envelope)
}

// CallDirect issues a zero-copy unary RPC over the selected lane without
// building an intermediate request envelope buffer.
func (s *adaptiveStripedConn) CallDirect(ctx context.Context, call rpc.Call) (rpc.Response, error) {
	lane, err := s.acquireLane()
	if err != nil {
		return rpc.Response{}, err
	}
	defer s.inflight.Add(-1)
	return transport.CallDirect(ctx, lane, call)
}

func (s *adaptiveStripedConn) OpenStream(method uint32, init []byte) (transport.Stream, error) {
	if s.closed.Load() {
		return nil, transport.ErrClosed
	}
	n := uint64(len(s.lanes))
	start := s.streamRR.Add(1) % n
	for i := uint64(0); i < n; i++ {
		if c := s.lanes[(start+i)%n]; !c.IsClosed() {
			return c.OpenStream(method, init)
		}
	}
	return nil, transport.ErrClosed
}

func (s *adaptiveStripedConn) NextPromiseID() uint32 {
	return s.promiseID.Add(1)
}

func (s *adaptiveStripedConn) IsClosed() bool {
	if s.closed.Load() {
		return true
	}
	for _, c := range s.lanes {
		if !c.IsClosed() {
			return false
		}
	}
	return true
}

func (s *adaptiveStripedConn) Close() error {
	var firstErr error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		for _, c := range s.lanes {
			if err := c.Close(); err != nil && !errors.Is(err, transport.ErrClosed) && firstErr == nil {
				firstErr = err
			}
		}
	})
	return firstErr
}

func (s *adaptiveStripedConn) TLS() *tls.ConnectionState {
	for _, c := range s.lanes {
		if !c.IsClosed() {
			if st := c.TLS(); st != nil {
				return st
			}
		}
	}
	if len(s.lanes) > 0 {
		return s.lanes[0].TLS()
	}
	return nil
}

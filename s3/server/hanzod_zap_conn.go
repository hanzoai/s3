package s3server

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"sync"
	"time"
)

// A lease server is asked several times for every file that is written, and a
// new connection costs a full ML-KEM-1024 and ML-DSA handshake, so finished
// connections are kept for the next request.
const (
	s3ZapIdleMax = 4                // open connections kept per server
	s3ZapIdleFor = 20 * time.Second // how long one is kept without use
)

type s3ZapIdleConn struct {
	net.Conn
	since time.Time
}

// s3ZapIdle holds the connections no request is using. Its zero value is ready.
type s3ZapIdle struct {
	mu     sync.Mutex
	conns  map[string][]s3ZapIdleConn
	closed bool
}

// take returns the most recently used connection to addr, or nil.
func (p *s3ZapIdle) take(addr string) net.Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := p.conns[addr]
	for len(list) > 0 {
		c := list[len(list)-1]
		list = list[:len(list)-1]
		p.conns[addr] = list
		if time.Since(c.since) < s3ZapIdleFor {
			return c.Conn
		}
		_ = c.Close()
	}
	return nil
}

// put keeps c for the next request to addr, or closes it when there are enough.
func (p *s3ZapIdle) put(addr string, c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.conns[addr]) >= s3ZapIdleMax {
		_ = c.Close()
		return
	}
	if p.conns == nil {
		p.conns = map[string][]s3ZapIdleConn{}
	}
	p.conns[addr] = append(p.conns[addr], s3ZapIdleConn{Conn: c, since: time.Now()})
}

func (p *s3ZapIdle) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, list := range p.conns {
		for _, c := range list {
			_ = c.Close()
		}
	}
	p.conns = nil
}

// dialZAP opens an authenticated connection to addr and introduces this node.
func (s *HanzodStore) dialZAP(ctx context.Context, addr string, deadline time.Time) (net.Conn, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	dialer := &tls.Dialer{NetDialer: &net.Dialer{}, Config: s.zapTLS.Clone()}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial Pure-PQ ZAP: %w", err)
	}
	_ = conn.SetDeadline(deadline)
	if err := s3WriteLEFrame(conn, s3EncodeZAPNodeIDHandshake(s.nodeID)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write ZAP handshake: %w", err)
	}
	peerHS, err := s3ReadLEFrame(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read ZAP handshake: %w", err)
	}
	if _, ok := s3DecodeZAPNodeIDHandshake(peerHS); !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("invalid ZAP peer handshake")
	}
	return conn, nil
}

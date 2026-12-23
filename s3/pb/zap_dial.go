package pb

import (
	"context"
	"crypto/tls"
	"net"
	"syscall"
	"time"

	"zap-proto.io/go/transport"
)

const (
	// zapDialTimeout bounds connecting and the TLS handshake together, so a
	// server that accepts and never answers cannot hold its caller.
	zapDialTimeout = 10 * time.Second
	// zapPeerTimeout is how long a peer may leave sent data unacknowledged, or
	// an idle connection's probes unanswered, before the connection is closed.
	//
	// A server that reboots with a new address answers nothing at the old one.
	// Without this limit the kernel retries for about 15 minutes, and every
	// stream on that connection looks healthy meanwhile: a volume server keeps
	// "sending" heartbeats to a master that is gone and registers with no other.
	zapPeerTimeout = 15 * time.Second
)

// dialPurePQ is transport.DialPurePQ with a time limit, and a connection that
// closes once the peer has not answered for peerTimeout; the transport offers no
// hook for its own dialer.
func dialPurePQ(addr string, conf *tls.Config, peerTimeout time.Duration) (transport.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), zapDialTimeout)
	defer cancel()

	d := net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     peerTimeout / 3,
			Interval: peerTimeout / 3,
			Count:    2,
		},
		Control: func(_, _ string, rc syscall.RawConn) error {
			return limitUnacked(rc, peerTimeout)
		},
	}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	cfg := transport.PurePQTLSConfig(conf)
	if cfg.ServerName == "" {
		if host, _, err := net.SplitHostPort(addr); err == nil {
			cfg.ServerName = host
		}
	}
	nc := tls.Client(raw, cfg)
	if err := nc.HandshakeContext(ctx); err != nil {
		_ = nc.Close()
		return nil, err
	}
	return transport.NewConn(nc, nil), nil
}

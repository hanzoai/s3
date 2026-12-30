// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package zapserver serves an http.Handler (Hanzo S3's s3api mux.Router) over
// 100% Pure Native Zero-Copy Binary PQ ZAP (MsgTypeOpRequest 0x82 /
// MsgTypeOpResponse 0x83 / MsgTypeStreamFrame 0x84 framed with a 4-byte
// big-endian length prefix over Strict Pure-PQ mTLS 1.3).
//
// Strict Pure-PQ is the default: TLS 1.3 with pure FIPS 203 ML-KEM-1024 key
// exchange, FIPS 204 ML-DSA-65 workload certificates (and ML-DSA-65/87 CA
// issuers) in mutual TLS, session tickets disabled, and persistent pooled
// connections. Hybrid (X25519MLKEM768) and legacy/classical
// (X25519/P-384/P-521, non-P-256 certs) require explicit opt-in via
// HANZO_ALLOW_HYBRID_CRYPTO=true or HANZO_ALLOW_LEGACY_CRYPTO=true. NIST P-256
// (tls.CurveP256, tls.SecP256r1MLKEM768, and elliptic.P256() ECDSA/ECDH leaf or
// CA certs) is strictly banned unconditionally under ALL modes.
package zapserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/authz"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

// DefaultEdgePort is the canonical Pure-PQ native binary ZAP API listen port
// for Hanzo S3 when HANZO_PQ_TLS_DIR certificates are present.
const DefaultEdgePort = 18902

// DefaultPQTLSPath is the canonical fleet Pure-PQ mTLS 1.3 bundle directory.
const DefaultPQTLSPath = "/etc/hanzo/pq-zap-tls"

var defaultPQTLSPath = DefaultPQTLSPath

// ErrP256Banned is returned whenever NIST P-256 (tls.CurveP256,
// tls.SecP256r1MLKEM768, or elliptic.P256() ECDSA/ECDH certificates) is
// encountered. P-256 is strictly banned under ALL crypto modes, including when
// HANZO_ALLOW_HYBRID_CRYPTO=true or HANZO_ALLOW_LEGACY_CRYPTO=true is set.
var ErrP256Banned = errors.New("zapserver: NIST P-256 (CurveP256 / ECDSA P-256) is strictly banned")

// CryptoPolicy captures the resolved TLS cryptographic policy.
// Strict Pure-PQ is the default when both opt-in env vars are unset.
// NIST P-256 is strictly banned unconditionally under ALL modes.
type CryptoPolicy struct {
	AllowHybrid bool
	AllowLegacy bool
}

// StrictPurePQ reports whether default Strict Pure-PQ mode is active
// (neither hybrid nor legacy/classical opt-in is enabled).
func (p CryptoPolicy) StrictPurePQ() bool {
	return !p.AllowHybrid && !p.AllowLegacy
}

// CurvePreferences returns the permitted TLS 1.3 key exchange groups for the
// active policy. NIST P-256 (tls.CurveP256, tls.SecP256r1MLKEM768) is NEVER
// included in any mode.
func (p CryptoPolicy) CurvePreferences() []tls.CurveID {
	switch {
	case p.AllowLegacy:
		return []tls.CurveID{
			tls.MLKEM1024,
			tls.X25519MLKEM768,
			tls.X25519,
			tls.CurveP384,
			tls.CurveP521,
		}
	case p.AllowHybrid:
		return []tls.CurveID{
			tls.MLKEM1024,
			tls.X25519MLKEM768,
		}
	default:
		return []tls.CurveID{tls.MLKEM1024}
	}
}

// ValidateCurve checks whether a negotiated TLS 1.3 CurveID is permitted under
// the policy. NIST P-256 curves (tls.CurveP256, tls.SecP256r1MLKEM768) are
// unconditionally rejected with ErrP256Banned in all modes.
func (p CryptoPolicy) ValidateCurve(curve tls.CurveID) error {
	if curve == tls.CurveP256 || curve == tls.SecP256r1MLKEM768 {
		if p.StrictPurePQ() {
			return fmt.Errorf("%w: %w: negotiated banned NIST P-256 curve %v", ErrP256Banned, transport.ErrPurePQRequired, curve)
		}
		return fmt.Errorf("%w: negotiated banned NIST P-256 curve %v (P-256 is banned under all crypto modes)", ErrP256Banned, curve)
	}
	for _, allowed := range p.CurvePreferences() {
		if curve == allowed {
			return nil
		}
	}
	if p.StrictPurePQ() {
		return fmt.Errorf("%w: negotiated curve %v, want MLKEM1024", transport.ErrPurePQRequired, curve)
	}
	return fmt.Errorf("%w: negotiated curve %v not permitted by active policy (%v)", transport.ErrPQRequired, curve, p.CurvePreferences())
}

// ResolveCryptoPolicy reads HANZO_ALLOW_HYBRID_CRYPTO and
// HANZO_ALLOW_LEGACY_CRYPTO from the environment. Both default to false
// (Strict Pure-PQ).
func ResolveCryptoPolicy() CryptoPolicy {
	return CryptoPolicy{
		AllowHybrid: envBoolTrue("HANZO_ALLOW_HYBRID_CRYPTO"),
		AllowLegacy: envBoolTrue("HANZO_ALLOW_LEGACY_CRYPTO"),
	}
}

func envBoolTrue(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
}

const (
	// streamThreshold promotes responses larger than 64 KiB (e.g. S3 objects)
	// to OpResponse(EdgeFlagStreaming) + MsgTypeStreamFrame chunks so large
	// bodies stream incrementally without unbounded memory buffering.
	streamThreshold = 64 << 10

	// maxStreamChunk bounds each streamed MsgTypeStreamFrame data chunk.
	maxStreamChunk = 64 << 10

	connReadBufSize         = 16 << 10
	defaultHandshakeTimeout = 10 * time.Second
)

// Config configures a Pure-PQ mTLS 1.3 native binary ZAP listener wrapping Handler.
type Config struct {
	// Addr is the TCP listen address (e.g. "0.0.0.0:18902" or "127.0.0.1:0").
	Addr string
	// CertFile, KeyFile, and CAFile locate the FIPS 204 ML-DSA-65 server
	// keypair and client CA bundle (file paths or inline PEM). Empty fields
	// fall back to S3_ZAP_TLS_*, HANZO_ZAP_TLS_*, HANZO_PQ_TLS_DIR, and
	// DefaultPQTLSPath.
	CertFile string
	KeyFile  string
	CAFile   string
	// TLSConfig is an optional pre-built TLS configuration (e.g. loaded from
	// security.toml via pb.MustPQServerTLSConfig or built in tests). It is
	// unconditionally hardened to Pure-PQ mTLS 1.3 — classical certs, P-256,
	// or weak settings are rejected fail-closed.
	TLSConfig *tls.Config
	// Handler is the http.Handler invoked for every MsgTypeOpRequest (required).
	Handler http.Handler
	// MaxFrameSize caps incoming binary ZAP frame sizes (defaults to 64 MiB).
	MaxFrameSize uint32
	// ReadTimeout bounds reading a frame from a client connection (0 = none).
	ReadTimeout time.Duration
	// WriteTimeout bounds writing a response frame to a client connection (0 = none).
	WriteTimeout time.Duration
	// HandshakeTimeout bounds the Pure-PQ TLS 1.3 handshake (defaults to 10s).
	HandshakeTimeout time.Duration
}

// Server serves an http.Handler over Pure-PQ mTLS 1.3 native binary ZAP
// (MsgTypeOpRequest 0x82 -> MsgTypeOpResponse 0x83 / MsgTypeStreamFrame 0x84).
type Server struct {
	rawLn            net.Listener
	tlsLn            net.Listener
	handler          http.Handler
	maxFrame         uint32
	readTimeout      time.Duration
	writeTimeout     time.Duration
	handshakeTimeout time.Duration

	mu       sync.Mutex
	draining bool
	closed   bool
	conns    map[net.Conn]struct{}

	inFlight  sync.WaitGroup
	connWG    sync.WaitGroup
	acceptWG  sync.WaitGroup
	closeOnce sync.Once
}

var (
	noBodyGetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }

	opRWPool = sync.Pool{
		New: func() any {
			return &opResponseWriter{
				hdr: make(http.Header, 8),
			}
		},
	}
)

// Listen binds cfg.Addr on TCP and starts serving cfg.Handler over Pure-PQ
// mTLS 1.3 native binary ZAP using the active CryptoPolicy (Strict Pure-PQ by
// default; hybrid/legacy require explicit env opt-in; NIST P-256 is always
// banned). Fails closed if certificates are missing, invalid, P-256, or
// non-ML-DSA-65 under default Strict Pure-PQ.
func Listen(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		return nil, errors.New("zapserver: listen address is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("zapserver: handler is required")
	}
	policy := ResolveCryptoPolicy()
	tlsCfg, err := resolveServerTLS(cfg, policy)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("zapserver: listen %s: %w", cfg.Addr, err)
	}
	return serveWithTLS(ln, cfg, tlsCfg, policy), nil
}

// Serve wraps an already-bound listener with Pure-PQ mTLS 1.3 native binary
// ZAP under the active CryptoPolicy and serves cfg.Handler. Takes ownership of ln.
func Serve(ln net.Listener, cfg Config) (*Server, error) {
	if ln == nil {
		return nil, errors.New("zapserver: listener is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("zapserver: handler is required")
	}
	policy := ResolveCryptoPolicy()
	tlsCfg, err := resolveServerTLS(cfg, policy)
	if err != nil {
		return nil, err
	}
	return serveWithTLS(ln, cfg, tlsCfg, policy), nil
}

func serveWithTLS(rawLn net.Listener, cfg Config, tlsCfg *tls.Config, policy CryptoPolicy) *Server {
	maxFrame := cfg.MaxFrameSize
	if maxFrame == 0 {
		maxFrame = DefaultMaxFrameSize
	}
	hsTimeout := cfg.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultHandshakeTimeout
	}

	var wrapped net.Listener
	switch {
	case policy.StrictPurePQ():
		wrapped = transport.WrapPurePQListener(rawLn, tlsCfg)
	case policy.AllowHybrid && !policy.AllowLegacy:
		wrapped = transport.WrapPQListener(rawLn, tlsCfg)
	default:
		wrapped = tls.NewListener(rawLn, tlsCfg)
	}

	s := &Server{
		rawLn:            rawLn,
		tlsLn:            wrapped,
		handler:          cfg.Handler,
		maxFrame:         maxFrame,
		readTimeout:      cfg.ReadTimeout,
		writeTimeout:     cfg.WriteTimeout,
		handshakeTimeout: hsTimeout,
		conns:            make(map[net.Conn]struct{}),
	}
	s.acceptWG.Add(1)
	go s.acceptLoop()
	return s
}

// Addr returns the listener's network address.
func (s *Server) Addr() net.Addr {
	return s.rawLn.Addr()
}

// Shutdown stops accepting new connections, waits for all in-flight binary ZAP
// operations to finish (or ctx to expire), and closes remaining connections.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()

	_ = s.rawLn.Close()

	done := make(chan struct{})
	go func() {
		s.inFlight.Wait()
		close(done)
	}()

	var waitErr error
	select {
	case <-done:
	case <-ctx.Done():
		waitErr = ctx.Err()
	}

	closeErr := s.Close()
	if waitErr != nil {
		return waitErr
	}
	if closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		return closeErr
	}
	return nil
}

// Close immediately closes the listener and all active connections and waits
// for handler goroutines to exit.
func (s *Server) Close() error {
	var lnErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.draining = true
		s.closed = true
		conns := make([]net.Conn, 0, len(s.conns))
		for c := range s.conns {
			conns = append(conns, c)
		}
		s.mu.Unlock()

		lnErr = s.rawLn.Close()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	s.acceptWG.Wait()
	s.connWG.Wait()
	return lnErr
}

func (s *Server) isDraining() bool {
	s.mu.Lock()
	d := s.draining
	s.mu.Unlock()
	return d
}

func (s *Server) trackConn(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining || s.closed {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Server) untrackConn(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
	_ = c.Close()
}

func (s *Server) acceptLoop() {
	defer s.acceptWG.Done()
	for {
		conn, err := s.tlsLn.Accept()
		if err != nil {
			if s.isDraining() || errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		if !s.trackConn(conn) {
			_ = conn.Close()
			continue
		}
		s.connWG.Add(1)
		go s.serveConn(conn)
	}
}

func (s *Server) serveConn(conn net.Conn) {
	defer s.connWG.Done()
	defer s.untrackConn(conn)

	tc, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	if tcp, ok := tc.NetConn().(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	hctx, hcancel := context.WithTimeout(context.Background(), s.handshakeTimeout)
	err := tc.HandshakeContext(hctx)
	hcancel()
	if err != nil {
		return
	}
	tlsState := tc.ConnectionState()

	br := bufio.NewReaderSize(tc, connReadBufSize)
	var rbuf []byte
	var wbuf []byte

	for {
		if s.isDraining() {
			return
		}
		if s.readTimeout > 0 {
			_ = tc.SetReadDeadline(time.Now().Add(s.readTimeout))
		} else {
			_ = tc.SetReadDeadline(time.Time{})
		}

		rbuf, err = ReadFrameInto(br, rbuf, s.maxFrame)
		if err != nil {
			return
		}

		msg, err := zaplib.Parse(rbuf)
		if err != nil {
			wbuf, _ = s.writeSimpleResponse(tc, wbuf, http.StatusBadRequest, "malformed ZAP frame: "+err.Error())
			return
		}
		if mt := msg.Flags() >> 8; mt != MsgTypeOpRequest {
			wbuf, _ = s.writeSimpleResponse(tc, wbuf, http.StatusBadRequest, fmt.Sprintf("unsupported ZAP message type 0x%02x", mt))
			return
		}
		opReq, err := ReadOpRequest(msg)
		if err != nil {
			wbuf, _ = s.writeSimpleResponse(tc, wbuf, http.StatusBadRequest, "malformed OpRequest: "+err.Error())
			return
		}

		s.inFlight.Add(1)
		var keepAlive bool
		wbuf, keepAlive = s.dispatchOp(tc, &tlsState, opReq, wbuf)
		s.inFlight.Done()
		if !keepAlive {
			return
		}
	}
}

func (s *Server) writeSimpleResponse(conn net.Conn, wbuf []byte, status int, message string) ([]byte, error) {
	if s.writeTimeout > 0 {
		_ = conn.SetWriteDeadline(time.Now().Add(s.writeTimeout))
	}
	raw := BuildOpResponseBytes(OpResponse{
		Status: uint32(status),
		Headers: []HeaderPair{
			{Key: "Content-Type", Value: "text/plain; charset=utf-8"},
			{Key: "Content-Length", Value: strconv.Itoa(len(message))},
		},
		Payload: []byte(message),
	})
	return WriteFrame(conn, wbuf, raw)
}

func (s *Server) dispatchOp(conn net.Conn, tlsState *tls.ConnectionState, opReq OpRequest, wbuf []byte) ([]byte, bool) {
	req, err := buildHTTPRequest(context.Background(), opReq, conn.RemoteAddr().String(), tlsState)
	if err != nil {
		wbuf, _ = s.writeSimpleResponse(conn, wbuf, http.StatusBadRequest, "invalid OpRequest: "+err.Error())
		return wbuf, false
	}

	rw := acquireOpRW(conn, opReq.StreamID, req.Method == http.MethodHead, wbuf, s.writeTimeout)
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				if !rw.wroteHeader && !rw.streamed {
					rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
					rw.WriteHeader(http.StatusInternalServerError)
					_, _ = rw.Write([]byte("internal server error"))
				}
			}
		}()
		s.handler.ServeHTTP(rw, req)
	}()

	err = rw.finish()
	outBuf := rw.wbuf
	releaseOpRW(rw)
	if panicked || err != nil {
		return outBuf, false
	}
	return outBuf, true
}

func buildHTTPRequest(ctx context.Context, opReq OpRequest, remoteAddr string, tlsState *tls.ConnectionState) (*http.Request, error) {
	opID := strings.TrimSpace(opReq.OpID)
	sp := strings.IndexByte(opID, ' ')
	if sp <= 0 || sp == len(opID)-1 {
		return nil, fmt.Errorf("expected OpID \"METHOD /path\", got %q", opReq.OpID)
	}
	method := strings.TrimSpace(opID[:sp])
	rawTarget := strings.TrimSpace(opID[sp+1:])
	if method == "" || rawTarget == "" {
		return nil, fmt.Errorf("empty method or target in OpID %q", opReq.OpID)
	}

	var u *url.URL
	var err error
	if rawTarget == "*" {
		u = &url.URL{Path: "*"}
	} else {
		u, err = url.ParseRequestURI(rawTarget)
		if err != nil {
			return nil, fmt.Errorf("parse request target %q: %w", rawTarget, err)
		}
	}

	hdr := make(http.Header, len(opReq.Headers)+6)
	var host string
	for _, kv := range opReq.Headers {
		if kv.Key == "" {
			continue
		}
		if strings.EqualFold(kv.Key, ":authority") {
			if host == "" {
				host = kv.Value
			}
			continue
		}
		ck := textproto.CanonicalMIMEHeaderKey(kv.Key)
		if ck == "Host" {
			if host == "" {
				host = kv.Value
			}
			continue
		}
		hdr[ck] = append(hdr[ck], kv.Value)
	}
	if opReq.TenantID != "" {
		hdr.Set(authz.HeaderOrg, opReq.TenantID)
	}
	if opReq.UserID != "" {
		hdr.Set(authz.HeaderUser, opReq.UserID)
	}
	if opReq.IsAdmin {
		hdr.Set(authz.HeaderUserAdmin, "true")
	}
	if opReq.Permissions != 0 {
		hdr.Set(authz.HeaderUserPermissions, strconv.FormatInt(opReq.Permissions, 10))
	}
	if opReq.EdgeFlags&EdgeFlagRateLimitCharged != 0 {
		hdr.Set(HeaderEdgeRateLimitCharged, "1")
	}
	if opReq.EdgeFlags&EdgeFlagBillingDecided != 0 {
		hdr.Set(HeaderEdgeBillingDecided, "1")
	}
	if host == "" && u.Host != "" {
		host = u.Host
	}

	var body io.ReadCloser = http.NoBody
	getBody := noBodyGetBody
	contentLen := int64(len(opReq.Payload))
	if len(opReq.Payload) > 0 {
		payload := opReq.Payload
		body = io.NopCloser(bytes.NewReader(payload))
		getBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payload)), nil
		}
	}

	req := &http.Request{
		Method:        method,
		URL:           u,
		Proto:         "ZAP/1.0",
		ProtoMajor:    1,
		ProtoMinor:    0,
		Header:        hdr,
		Body:          body,
		GetBody:       getBody,
		ContentLength: contentLen,
		Host:          host,
		RemoteAddr:    remoteAddr,
		RequestURI:    rawTarget,
		TLS:           tlsState,
	}
	return req.WithContext(ctx), nil
}

type opResponseWriter struct {
	conn         net.Conn
	streamID     string
	headOnly     bool
	writeTimeout time.Duration

	hdr         http.Header
	status      int
	wroteHeader bool
	streamed    bool
	seq         uint64
	buf         bytes.Buffer
	wbuf        []byte
	sendErr     error
}

func acquireOpRW(conn net.Conn, streamID string, headOnly bool, wbuf []byte, writeTimeout time.Duration) *opResponseWriter {
	rw := opRWPool.Get().(*opResponseWriter)
	rw.conn = conn
	rw.streamID = streamID
	rw.headOnly = headOnly
	rw.writeTimeout = writeTimeout
	rw.status = 0
	rw.wroteHeader = false
	rw.streamed = false
	rw.seq = 0
	rw.sendErr = nil
	rw.wbuf = wbuf
	rw.buf.Reset()
	clear(rw.hdr)
	return rw
}

func releaseOpRW(rw *opResponseWriter) {
	rw.conn = nil
	rw.streamID = ""
	rw.wbuf = nil
	rw.sendErr = nil
	clear(rw.hdr)
	if rw.buf.Cap() > streamThreshold {
		rw.buf = bytes.Buffer{}
	} else {
		rw.buf.Reset()
	}
	opRWPool.Put(rw)
}

func (w *opResponseWriter) Header() http.Header {
	return w.hdr
}

func (w *opResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	if code >= 100 && code <= 199 {
		return
	}
	w.status = code
	w.wroteHeader = true
}

func bodyAllowedForStatus(status int) bool {
	if status >= 100 && status <= 199 {
		return false
	}
	return status != http.StatusNoContent && status != http.StatusNotModified
}

func (w *opResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.sendErr != nil {
		return 0, w.sendErr
	}
	if w.headOnly || !bodyAllowedForStatus(w.status) {
		return len(p), nil
	}
	if len(p) == 0 {
		return 0, nil
	}
	if w.streamed {
		if err := w.sendDataChunks(p); err != nil {
			w.sendErr = err
			return 0, err
		}
		return len(p), nil
	}
	if w.buf.Len()+len(p) > streamThreshold {
		if err := w.promoteStreaming(p); err != nil {
			w.sendErr = err
			return 0, err
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

func (w *opResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.sendErr != nil {
		return
	}
	if w.headOnly || !bodyAllowedForStatus(w.status) {
		return
	}
	if !w.streamed {
		if err := w.promoteStreaming(nil); err != nil {
			w.sendErr = err
		}
		return
	}
	if w.buf.Len() > 0 {
		if err := w.sendDataChunks(w.buf.Bytes()); err != nil {
			w.sendErr = err
			return
		}
		w.buf.Reset()
	}
}

func (w *opResponseWriter) writeRawFrame(raw []byte) error {
	if w.writeTimeout > 0 {
		_ = w.conn.SetWriteDeadline(time.Now().Add(w.writeTimeout))
	} else {
		_ = w.conn.SetWriteDeadline(time.Time{})
	}
	var err error
	w.wbuf, err = WriteFrame(w.conn, w.wbuf, raw)
	return err
}

func (w *opResponseWriter) collectHeaderPairs() []HeaderPair {
	n := 0
	for _, vals := range w.hdr {
		n += len(vals)
	}
	pairs := make([]HeaderPair, 0, n)
	for k, vals := range w.hdr {
		for _, v := range vals {
			pairs = append(pairs, HeaderPair{Key: k, Value: v})
		}
	}
	return pairs
}

func (w *opResponseWriter) promoteStreaming(extra []byte) error {
	w.streamed = true
	initial := w.buf.Bytes()
	if w.hdr.Get("Content-Type") == "" {
		if len(initial) > 0 {
			w.hdr.Set("Content-Type", http.DetectContentType(initial))
		} else if len(extra) > 0 {
			w.hdr.Set("Content-Type", http.DetectContentType(extra))
		}
	}

	raw := BuildOpResponseBytes(OpResponse{
		Status:    uint32(w.status),
		EdgeFlags: EdgeFlagStreaming,
		Headers:   w.collectHeaderPairs(),
		Payload:   initial,
	})
	w.buf.Reset()
	if err := w.writeRawFrame(raw); err != nil {
		return err
	}
	if len(extra) > 0 {
		return w.sendDataChunks(extra)
	}
	return nil
}

func (w *opResponseWriter) sendDataChunks(data []byte) error {
	for len(data) > 0 {
		chunk := data
		if len(chunk) > maxStreamChunk {
			chunk = data[:maxStreamChunk]
		}
		w.seq++
		raw := BuildStreamFrameBytes(StreamFrame{
			StreamID: w.streamID,
			Seq:      w.seq,
			Flags:    StreamFlagData,
			Data:     chunk,
		})
		if err := w.writeRawFrame(raw); err != nil {
			return err
		}
		data = data[len(chunk):]
	}
	return nil
}

func (w *opResponseWriter) finish() error {
	if w.sendErr != nil {
		return w.sendErr
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.streamed {
		if w.buf.Len() > 0 {
			if err := w.sendDataChunks(w.buf.Bytes()); err != nil {
				w.sendErr = err
				return err
			}
			w.buf.Reset()
		}
		w.seq++
		endRaw := BuildStreamFrameBytes(StreamFrame{
			StreamID: w.streamID,
			Seq:      w.seq,
			Flags:    StreamFlagEnd,
		})
		if err := w.writeRawFrame(endRaw); err != nil {
			w.sendErr = err
			return err
		}
		return nil
	}

	var body []byte
	if !w.headOnly && bodyAllowedForStatus(w.status) {
		body = w.buf.Bytes()
		if len(body) > 0 && w.hdr.Get("Content-Type") == "" {
			w.hdr.Set("Content-Type", http.DetectContentType(body))
		}
		if w.hdr.Get("Content-Length") == "" {
			w.hdr.Set("Content-Length", strconv.Itoa(len(body)))
		}
	}

	raw := BuildOpResponseBytes(OpResponse{
		Status:  uint32(w.status),
		Headers: w.collectHeaderPairs(),
		Payload: body,
	})
	if err := w.writeRawFrame(raw); err != nil {
		w.sendErr = err
		return err
	}
	return nil
}

// --- Pure-PQ mTLS 1.3 TLS resolution & unconditional P-256 ban ---

func tlsBundleExists(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	for _, name := range []string{"tls.crt", "tls.key", "ca.crt"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

// HasPQTLSBundle reports whether a complete Pure-PQ TLS bundle
// ({tls.crt,tls.key,ca.crt}) exists in HANZO_PQ_TLS_DIR (or DefaultPQTLSPath
// when HANZO_PQ_TLS_DIR is unset).
func HasPQTLSBundle() bool {
	if dir := strings.TrimSpace(os.Getenv("HANZO_PQ_TLS_DIR")); dir != "" {
		return tlsBundleExists(dir)
	}
	return tlsBundleExists(defaultPQTLSPath)
}

// LoadPurePQTLS loads a Strict Pure-PQ mTLS 1.3 server *tls.Config from file
// paths or inline PEM strings, falling back to S3_ZAP_TLS_*, HANZO_ZAP_TLS_*,
// HANZO_PQ_TLS_DIR, and DefaultPQTLSPath. Every workload cert must use FIPS 204
// ML-DSA-65 and every CA cert must use ML-DSA-65 or ML-DSA-87.
func LoadPurePQTLS(certFile, keyFile, caFile string) (*tls.Config, error) {
	return loadServerTLSWithPolicy(certFile, keyFile, caFile, CryptoPolicy{})
}

// LoadServerTLS loads an mTLS 1.3 server *tls.Config governed by
// ResolveCryptoPolicy() (Strict Pure-PQ by default; hybrid/legacy opt-in via
// HANZO_ALLOW_HYBRID_CRYPTO / HANZO_ALLOW_LEGACY_CRYPTO; NIST P-256 strictly
// banned unconditionally).
func LoadServerTLS(certFile, keyFile, caFile string) (*tls.Config, error) {
	return loadServerTLSWithPolicy(certFile, keyFile, caFile, ResolveCryptoPolicy())
}

func loadServerTLSWithPolicy(certFile, keyFile, caFile string, policy CryptoPolicy) (*tls.Config, error) {
	certVal := firstNonEmpty(certFile, os.Getenv("S3_ZAP_TLS_CERT"), os.Getenv("HANZO_ZAP_TLS_CERT"))
	keyVal := firstNonEmpty(keyFile, os.Getenv("S3_ZAP_TLS_KEY"), os.Getenv("HANZO_ZAP_TLS_KEY"))
	caVal := firstNonEmpty(caFile, os.Getenv("S3_ZAP_TLS_CA"), os.Getenv("HANZO_ZAP_TLS_CA"))

	if dir := strings.TrimSpace(os.Getenv("HANZO_PQ_TLS_DIR")); dir != "" {
		if certVal == "" {
			certVal = filepath.Join(dir, "tls.crt")
		}
		if keyVal == "" {
			keyVal = filepath.Join(dir, "tls.key")
		}
		if caVal == "" {
			caVal = filepath.Join(dir, "ca.crt")
		}
	} else if certVal == "" && keyVal == "" && caVal == "" && tlsBundleExists(defaultPQTLSPath) {
		certVal = filepath.Join(defaultPQTLSPath, "tls.crt")
		keyVal = filepath.Join(defaultPQTLSPath, "tls.key")
		caVal = filepath.Join(defaultPQTLSPath, "ca.crt")
	}

	if certVal == "" || keyVal == "" || caVal == "" {
		return nil, fmt.Errorf("%w: zapserver requires Pure-PQ mTLS cert, key, and CA (set grpc.s3.{cert,key}+grpc.ca, S3_ZAP_TLS_{CERT,KEY,CA}, HANZO_ZAP_TLS_{CERT,KEY,CA}, or HANZO_PQ_TLS_DIR)",
			transport.ErrPurePQRequired)
	}

	certPEM, err := readPEMOrFile(certVal, "cert")
	if err != nil {
		return nil, err
	}
	keyPEM, err := readPEMOrFile(keyVal, "key")
	if err != nil {
		return nil, err
	}
	caPEM, err := readPEMOrFile(caVal, "ca")
	if err != nil {
		return nil, err
	}

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("zapserver: load server keypair: %w", err)
	}
	if err := validateTLSCert(pair, policy); err != nil {
		return nil, err
	}
	pool, err := ParseCAPool(caPEM, policy)
	if err != nil {
		return nil, err
	}

	return hardenServerTLSWithPolicy(&tls.Config{
		Certificates: []tls.Certificate{pair},
		ClientCAs:    pool,
	}, policy)
}

func resolveServerTLS(cfg Config, policy CryptoPolicy) (*tls.Config, error) {
	if cfg.TLSConfig != nil {
		return hardenServerTLSWithPolicy(cfg.TLSConfig, policy)
	}
	return loadServerTLSWithPolicy(cfg.CertFile, cfg.KeyFile, cfg.CAFile, policy)
}

func hardenServerTLSWithPolicy(base *tls.Config, policy CryptoPolicy) (*tls.Config, error) {
	if base == nil {
		return nil, fmt.Errorf("%w: zapserver requires non-nil TLS config", transport.ErrPurePQRequired)
	}
	if len(base.Certificates) == 0 && base.GetCertificate == nil && base.GetConfigForClient == nil {
		return nil, fmt.Errorf("%w: zapserver requires server certificate", transport.ErrPurePQRequired)
	}
	if base.ClientCAs == nil {
		return nil, fmt.Errorf("%w: zapserver requires ClientCAs for mTLS", transport.ErrPurePQRequired)
	}
	for i := range base.Certificates {
		if err := validateTLSCert(base.Certificates[i], policy); err != nil {
			return nil, err
		}
	}

	c := base.Clone()
	c.MinVersion = tls.VersionTLS13
	c.MaxVersion = tls.VersionTLS13
	c.ClientAuth = tls.RequireAndVerifyClientCert
	c.SessionTicketsDisabled = true
	c.InsecureSkipVerify = false
	c.NextProtos = nil // Native binary PQ ZAP directly over TLS 1.3 (no zap-stream/1 tunnel).
	c.CurvePreferences = policy.CurvePreferences()

	if prevGetCert := c.GetCertificate; prevGetCert != nil {
		c.GetCertificate = func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			cert, err := prevGetCert(chi)
			if err != nil || cert == nil {
				return cert, err
			}
			if err := validateTLSCert(*cert, policy); err != nil {
				return nil, err
			}
			return cert, nil
		}
	}

	prevVerifyPeer := c.VerifyPeerCertificate
	c.VerifyPeerCertificate = func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
		if err := validatePeerCertificates(rawCerts, verifiedChains, policy); err != nil {
			return err
		}
		if prevVerifyPeer != nil {
			return prevVerifyPeer(rawCerts, verifiedChains)
		}
		return nil
	}

	var hardened *tls.Config
	switch {
	case policy.StrictPurePQ():
		hardened = transport.PurePQTLSConfig(c)
	case policy.AllowHybrid && !policy.AllowLegacy:
		hardened = transport.PQTLSConfig(c)
	default:
		hardened = c
	}

	prevVerify := hardened.VerifyConnection
	hardened.VerifyConnection = func(cs tls.ConnectionState) error {
		if cs.Version != tls.VersionTLS13 {
			return fmt.Errorf("%w: zapserver negotiated TLS version 0x%04x, want TLS 1.3",
				transport.ErrPQRequired, cs.Version)
		}
		if err := policy.ValidateCurve(cs.CurveID); err != nil {
			return err
		}
		if cs.DidResume || len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) == 0 {
			return fmt.Errorf("%w: zapserver requires fresh verified mTLS peer identity",
				transport.ErrPurePQRequired)
		}
		for i, cert := range cs.PeerCertificates {
			if err := ValidateCert(cert, i > 0, fmt.Sprintf("peer cert[%d]", i), policy); err != nil {
				return err
			}
		}
		for ci, chain := range cs.VerifiedChains {
			for i, cert := range chain {
				if err := ValidateCert(cert, i > 0, fmt.Sprintf("verified chain[%d][%d]", ci, i), policy); err != nil {
					return err
				}
			}
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	return hardened, nil
}

// HardenHTTPSTLS applies CryptoPolicy hardening and the unconditional NIST
// P-256 ban to an S3 HTTPS *tls.Config in place. It never includes
// tls.CurveP256 or tls.SecP256r1MLKEM768 in CurvePreferences, validates static
// and dynamic server certificates, and rejects P-256 leaf/CA certificates in
// VerifyPeerCertificate and VerifyConnection under ALL modes.
func HardenHTTPSTLS(cfg *tls.Config, policy CryptoPolicy) error {
	if cfg == nil {
		return fmt.Errorf("%w: nil HTTPS TLS config", transport.ErrPurePQRequired)
	}
	for i := range cfg.Certificates {
		if err := validateTLSCert(cfg.Certificates[i], policy); err != nil {
			return err
		}
	}
	if cfg.MinVersion < tls.VersionTLS13 {
		cfg.MinVersion = tls.VersionTLS13
	}
	cfg.CurvePreferences = policy.CurvePreferences()

	if prevGetCert := cfg.GetCertificate; prevGetCert != nil {
		cfg.GetCertificate = func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			cert, err := prevGetCert(chi)
			if err != nil || cert == nil {
				return cert, err
			}
			if err := validateTLSCert(*cert, policy); err != nil {
				return nil, err
			}
			return cert, nil
		}
	}

	prevVerifyPeer := cfg.VerifyPeerCertificate
	cfg.VerifyPeerCertificate = func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
		if err := validatePeerCertificates(rawCerts, verifiedChains, policy); err != nil {
			return err
		}
		if prevVerifyPeer != nil {
			return prevVerifyPeer(rawCerts, verifiedChains)
		}
		return nil
	}

	prevVerifyConn := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := policy.ValidateCurve(cs.CurveID); err != nil {
			return err
		}
		for i, cert := range cs.PeerCertificates {
			if err := ValidateCert(cert, i > 0, fmt.Sprintf("peer cert[%d]", i), policy); err != nil {
				return err
			}
		}
		for ci, chain := range cs.VerifiedChains {
			for i, cert := range chain {
				if err := ValidateCert(cert, i > 0, fmt.Sprintf("verified chain[%d][%d]", ci, i), policy); err != nil {
					return err
				}
			}
		}
		if prevVerifyConn != nil {
			return prevVerifyConn(cs)
		}
		return nil
	}
	return nil
}

func validatePeerCertificates(rawCerts [][]byte, verifiedChains [][]*x509.Certificate, policy CryptoPolicy) error {
	for i, der := range rawCerts {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("zapserver parse peer cert[%d]: %w", i, err)
		}
		if err := ValidateCert(parsed, i > 0, fmt.Sprintf("peer cert[%d]", i), policy); err != nil {
			return err
		}
	}
	for ci, chain := range verifiedChains {
		for i, cert := range chain {
			if err := ValidateCert(cert, i > 0, fmt.Sprintf("verified chain[%d][%d]", ci, i), policy); err != nil {
				return err
			}
		}
	}
	return nil
}

func isP256Cert(cert *x509.Certificate) bool {
	if cert == nil {
		return false
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); ok && pub != nil && pub.Curve == elliptic.P256() {
		return true
	}
	if pub, ok := cert.PublicKey.(*ecdh.PublicKey); ok && pub != nil && pub.Curve() == ecdh.P256() {
		return true
	}
	return false
}

// ValidateCert enforces the active CryptoPolicy on cert. NIST P-256 ECDSA/ECDH
// certificates (both leaf and CA) are ALWAYS rejected with ErrP256Banned under
// ALL modes. Under default Strict Pure-PQ, only FIPS 204 ML-DSA-65 leaves and
// ML-DSA-65/87 CAs are permitted.
func ValidateCert(cert *x509.Certificate, isCA bool, label string, policy CryptoPolicy) error {
	if cert == nil {
		return fmt.Errorf("%w: zapserver nil %s", transport.ErrPurePQRequired, label)
	}
	if isP256Cert(cert) {
		if policy.StrictPurePQ() {
			return fmt.Errorf("%w: %w: zapserver %s uses banned NIST P-256 key",
				ErrP256Banned, transport.ErrPurePQRequired, label)
		}
		return fmt.Errorf("%w: zapserver %s uses banned NIST P-256 key (P-256 is banned under all crypto modes)",
			ErrP256Banned, label)
	}
	if policy.StrictPurePQ() {
		return verifyStrictMLDSACert(cert, isCA, label)
	}
	return nil
}

func verifyStrictMLDSACert(cert *x509.Certificate, isCA bool, label string) error {
	if cert == nil {
		return fmt.Errorf("%w: zapserver nil %s", transport.ErrPurePQRequired, label)
	}
	if isP256Cert(cert) {
		return fmt.Errorf("%w: %w: zapserver %s uses banned NIST P-256 key",
			ErrP256Banned, transport.ErrPurePQRequired, label)
	}
	if cert.PublicKeyAlgorithm != x509.MLDSA {
		return fmt.Errorf("%w: zapserver %s uses %v/%v, want FIPS 204 ML-DSA-65",
			transport.ErrPurePQRequired, label, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	if !ok || pub == nil {
		return fmt.Errorf("%w: zapserver %s missing ML-DSA public key", transport.ErrPurePQRequired, label)
	}
	if cert.IsCA != isCA {
		return fmt.Errorf("%w: zapserver %s unexpected CA flag=%v (want %v)",
			transport.ErrPurePQRequired, label, cert.IsCA, isCA)
	}
	if isCA {
		if pub.Parameters() != mldsa.MLDSA65() && pub.Parameters() != mldsa.MLDSA87() {
			return fmt.Errorf("%w: zapserver %s uses unsupported CA key parameters (want ML-DSA-65 or ML-DSA-87)",
				transport.ErrPurePQRequired, label)
		}
	} else if pub.Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: zapserver %s uses unsupported leaf key parameters (want ML-DSA-65)",
			transport.ErrPurePQRequired, label)
	}
	if cert.SignatureAlgorithm != x509.MLDSA65 && cert.SignatureAlgorithm != x509.MLDSA87 {
		return fmt.Errorf("%w: zapserver %s uses signature %v, want ML-DSA-65/87",
			transport.ErrPurePQRequired, label, cert.SignatureAlgorithm)
	}
	return nil
}

func validateTLSCert(cert tls.Certificate, policy CryptoPolicy) error {
	if len(cert.Certificate) == 0 {
		if cert.Leaf != nil {
			return ValidateCert(cert.Leaf, false, "server leaf", policy)
		}
		return fmt.Errorf("%w: zapserver empty server certificate chain", transport.ErrPurePQRequired)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: zapserver parse server cert[%d]: %v", transport.ErrPurePQRequired, i, err)
		}
		if err := ValidateCert(parsed, i > 0, fmt.Sprintf("server cert[%d]", i), policy); err != nil {
			return err
		}
	}
	return nil
}

// ParseCAPool parses PEM-encoded CA certificates and validates every CA against
// policy (always rejecting NIST P-256 CA certs under ALL modes, and enforcing
// ML-DSA-65/87 under default Strict Pure-PQ).
func ParseCAPool(caPEM []byte, policy CryptoPolicy) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	rest := caPEM
	found := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: zapserver parse CA cert[%d]: %v", transport.ErrPurePQRequired, found, err)
		}
		if err := ValidateCert(parsed, true, fmt.Sprintf("CA cert[%d]", found), policy); err != nil {
			return nil, err
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: zapserver CA bundle contains no certificates", transport.ErrPurePQRequired)
	}
	return pool, nil
}

func readPEMOrFile(val, label string) ([]byte, error) {
	if strings.Contains(val, "-----BEGIN") {
		return []byte(val), nil
	}
	b, err := os.ReadFile(val)
	if err != nil {
		return nil, fmt.Errorf("zapserver: read %s (%s): %w", label, val, err)
	}
	return b, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

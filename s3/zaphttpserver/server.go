// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package zaphttpserver serves an http.Handler (specifically Hanzo S3's
// s3api mux.Router) over a Pure-PQ mTLS 1.3 ZAP listener
// (zap-proto.io/go v1.9.10, ALPN "zap-stream/1") with zero duplicated
// route handlers.
//
// Security is unconditional: whenever enabled, the listener requires TLS 1.3
// with pure FIPS 203 ML-KEM-1024 key exchange, FIPS 204 ML-DSA-65 workload
// certificates (and ML-DSA-65/87 CA issuers) in mutual TLS, session tickets
// disabled, and ALPN "zap-stream/1". Classical TLS, hybrid downgrade, missing
// client certificates, and plaintext are rejected closed.
//
// Large S3 objects stream in both directions without unbounded memory
// buffering:
//   - Large GET responses (>64 KiB or explicit Flush) automatically promote to
//     FrameResponseHead followed by <=64 KiB data chunks until stream EOF.
//   - Large PUT/POST uploads either stream directly from the ZAP stream via
//     MethodHTTPStream / X-Zap-Stream-Body: 1 (zero-buffer io.ReadCloser) or
//     borrow the decoded request frame slice in place without a second copy.
package zaphttpserver

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

const (
	// ALPN is the TLS 1.3 Application-Layer Protocol Negotiation token for
	// multiplexed zap-proto.io/go v1.9.10 streams carrying ZAP-HTTP frames.
	ALPN = "zap-stream/1"

	// MethodHTTP is the ZAP stream method ordinal carrying a standard ZAP-HTTP
	// request (FrameRequest in init; optional streamed body when the header
	// X-Zap-Stream-Body: 1 is set with an empty inline body).
	MethodHTTP uint32 = 1

	// MethodHTTPStream is the ZAP stream method ordinal carrying a request
	// header frame in init followed by streamed request body chunks on the
	// bidirectional transport.Stream until the client half-closes (CloseSend).
	MethodHTTPStream uint32 = 2

	// HeaderStreamBody opts a MethodHTTP request with an empty inline body into
	// reading its request body incrementally from the ZAP stream until EOF.
	HeaderStreamBody = "X-Zap-Stream-Body"

	// HeaderStreamContentLength optionally conveys the exact byte length of a
	// streamed request body (since zap-proto.io/http treats Content-Length as
	// frame-owned on FrameRequest).
	HeaderStreamContentLength = "X-Zap-Content-Length"

	// streamThreshold promotes responses larger than 64 KiB (e.g. S3 objects)
	// to FrameResponseHead + streamed chunks automatically so large bodies do
	// not buffer unboundedly in memory.
	streamThreshold = 64 << 10

	// maxStreamChunk bounds each streamed data frame to stay friendly to TLS
	// record batching (256 KiB writeLoop coalescing in zap-proto.io/go).
	maxStreamChunk = 64 << 10
)

// Config configures a Pure-PQ mTLS 1.3 ZAP-HTTP listener wrapping Handler.
type Config struct {
	// Addr is the TCP listen address (e.g. "0.0.0.0:19005" or "127.0.0.1:0").
	Addr string
	// CertFile, KeyFile, and CAFile locate the FIPS 204 ML-DSA-65 server
	// keypair and client CA bundle (file paths or inline PEM). Empty fields
	// fall back to S3_ZAP_TLS_*, HANZO_ZAP_TLS_*, and HANZO_PQ_TLS_DIR.
	CertFile string
	KeyFile  string
	CAFile   string
	// TLSConfig is an optional pre-built TLS configuration (e.g. loaded from
	// security.toml via pb.MustPQServerTLSConfig or built in tests). It is
	// unconditionally hardened to Pure-PQ mTLS 1.3 + ALPN "zap-stream/1" —
	// classical certs or weak settings are rejected fail-closed.
	TLSConfig *tls.Config
	// Handler is the http.Handler invoked for every ZAP-HTTP request (required).
	Handler http.Handler
}

// Server serves an http.Handler over Pure-PQ mTLS 1.3 ZAP ("zap-stream/1").
type Server struct {
	rawLn   net.Listener
	srv     *transport.Server
	handler http.Handler

	mu       sync.RWMutex
	draining bool
	inFlight sync.WaitGroup

	closeOnce sync.Once
}

var (
	noBodyGetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }

	streamRWPool = sync.Pool{
		New: func() any {
			return &streamResponseWriter{
				hdr: make(http.Header, 8),
			}
		},
	}
)

func acquireStreamRW(st transport.Stream) *streamResponseWriter {
	rw := streamRWPool.Get().(*streamResponseWriter)
	rw.st = st
	rw.status = 0
	rw.wroteHeader = false
	rw.streamed = false
	rw.sendErr = nil
	rw.buf.Reset()
	clear(rw.hdr)
	return rw
}

func releaseStreamRW(rw *streamResponseWriter) {
	rw.st = nil
	rw.sendErr = nil
	clear(rw.hdr)
	if rw.buf.Cap() > streamThreshold {
		rw.buf = bytes.Buffer{}
	} else {
		rw.buf.Reset()
	}
	streamRWPool.Put(rw)
}

// Listen binds cfg.Addr on TCP and starts serving cfg.Handler over Pure-PQ
// mTLS 1.3 ZAP ("zap-stream/1"). Fails closed if certificates are missing,
// invalid, or non-ML-DSA-65.
func Listen(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		return nil, errors.New("zaphttpserver: listen address is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("zaphttpserver: handler is required")
	}
	tlsCfg, err := resolveServerTLS(cfg)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("zaphttpserver: listen %s: %w", cfg.Addr, err)
	}
	return serveWithTLS(ln, cfg.Handler, tlsCfg), nil
}

// Serve wraps an already-bound listener with Pure-PQ mTLS 1.3 ZAP
// ("zap-stream/1") and serves cfg.Handler. It takes ownership of ln.
func Serve(ln net.Listener, cfg Config) (*Server, error) {
	if ln == nil {
		return nil, errors.New("zaphttpserver: listener is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("zaphttpserver: handler is required")
	}
	tlsCfg, err := resolveServerTLS(cfg)
	if err != nil {
		return nil, err
	}
	return serveWithTLS(ln, cfg.Handler, tlsCfg), nil
}

func serveWithTLS(rawLn net.Listener, handler http.Handler, tlsCfg *tls.Config) *Server {
	s := &Server{
		rawLn:   rawLn,
		handler: handler,
	}
	wrapped := transport.WrapPurePQListener(rawLn, tlsCfg)
	s.srv = transport.ServeStream(wrapped, nil, s.handleStream)
	return s
}

// Addr returns the listener's network address.
func (s *Server) Addr() net.Addr {
	return s.rawLn.Addr()
}

// Shutdown stops accepting new connections, waits for all in-flight ZAP
// requests to finish (or ctx to expire), and closes remaining connections.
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

// Close immediately closes the listener and all active connections.
func (s *Server) Close() error {
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()

	var err error
	s.closeOnce.Do(func() {
		err = s.srv.Close()
	})
	return err
}

// LoadPurePQTLS loads a Pure-PQ mTLS 1.3 server *tls.Config from file paths or
// inline PEM strings, falling back to S3_ZAP_TLS_*, HANZO_ZAP_TLS_*, and
// HANZO_PQ_TLS_DIR. Every workload cert must use FIPS 204 ML-DSA-65 and every
// CA cert must use ML-DSA-65 or ML-DSA-87.
func LoadPurePQTLS(certFile, keyFile, caFile string) (*tls.Config, error) {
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
	}

	if certVal == "" || keyVal == "" || caVal == "" {
		return nil, fmt.Errorf("%w: zaphttpserver requires Pure-PQ mTLS cert, key, and CA (set grpc.s3.{cert,key}+grpc.ca, S3_ZAP_TLS_{CERT,KEY,CA}, HANZO_ZAP_TLS_{CERT,KEY,CA}, or HANZO_PQ_TLS_DIR)",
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
		return nil, fmt.Errorf("zaphttpserver: load server keypair: %w", err)
	}
	if err := verifyPQTLSCert(pair); err != nil {
		return nil, err
	}
	caPool, err := parsePurePQCAPool(caPEM)
	if err != nil {
		return nil, err
	}

	return hardenServerTLS(&tls.Config{
		Certificates: []tls.Certificate{pair},
		ClientCAs:    caPool,
	})
}

func resolveServerTLS(cfg Config) (*tls.Config, error) {
	if cfg.TLSConfig != nil {
		return hardenServerTLS(cfg.TLSConfig)
	}
	return LoadPurePQTLS(cfg.CertFile, cfg.KeyFile, cfg.CAFile)
}

// hardenServerTLS unconditionally enforces Pure-PQ mTLS 1.3 (ML-KEM-1024 +
// FIPS 204 ML-DSA-65 workload / ML-DSA-65/87 CA certs) and ALPN "zap-stream/1".
func hardenServerTLS(base *tls.Config) (*tls.Config, error) {
	if base == nil {
		return nil, fmt.Errorf("%w: zaphttpserver requires non-nil TLS config", transport.ErrPurePQRequired)
	}
	if len(base.Certificates) == 0 && base.GetCertificate == nil && base.GetConfigForClient == nil {
		return nil, fmt.Errorf("%w: zaphttpserver requires server ML-DSA-65 certificate", transport.ErrPurePQRequired)
	}
	if base.ClientCAs == nil {
		return nil, fmt.Errorf("%w: zaphttpserver requires ClientCAs for Pure-PQ mTLS", transport.ErrPurePQRequired)
	}
	for i := range base.Certificates {
		if err := verifyPQTLSCert(base.Certificates[i]); err != nil {
			return nil, err
		}
	}

	c := base.Clone()
	c.MinVersion = tls.VersionTLS13
	c.MaxVersion = tls.VersionTLS13
	c.ClientAuth = tls.RequireAndVerifyClientCert
	c.SessionTicketsDisabled = true
	c.InsecureSkipVerify = false
	c.NextProtos = []string{ALPN}

	pqCfg := transport.PurePQTLSConfig(c)
	prevVerify := pqCfg.VerifyConnection
	pqCfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if cs.NegotiatedProtocol != ALPN {
			return fmt.Errorf("%w: zaphttpserver negotiated ALPN %q, want %q",
				transport.ErrPurePQRequired, cs.NegotiatedProtocol, ALPN)
		}
		if cs.DidResume || len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) == 0 {
			return fmt.Errorf("%w: zaphttpserver requires fresh verified ML-DSA-65 mTLS peer identity",
				transport.ErrPurePQRequired)
		}
		for i, cert := range cs.PeerCertificates {
			if err := verifyStrictMLDSACert(cert, i > 0, fmt.Sprintf("peer cert[%d]", i)); err != nil {
				return err
			}
		}
		for ci, chain := range cs.VerifiedChains {
			for i, cert := range chain {
				if err := verifyStrictMLDSACert(cert, i > 0, fmt.Sprintf("verified chain[%d][%d]", ci, i)); err != nil {
					return err
				}
			}
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	return pqCfg, nil
}

// verifyStrictMLDSACert enforces FIPS 204 ML-DSA-65 for leaf identities and
// ML-DSA-65 (or ML-DSA-87 during CA rotation) for CA issuers, rejecting
// ML-DSA-44, ML-DSA-87 leaves, ECDSA, RSA, and Ed25519 certificates.
func verifyStrictMLDSACert(cert *x509.Certificate, isCA bool, label string) error {
	if cert == nil {
		return fmt.Errorf("%w: zaphttpserver nil %s", transport.ErrPurePQRequired, label)
	}
	if cert.PublicKeyAlgorithm != x509.MLDSA {
		return fmt.Errorf("%w: zaphttpserver %s uses %v/%v, want FIPS 204 ML-DSA-65",
			transport.ErrPurePQRequired, label, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
	}
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	if !ok || pub == nil {
		return fmt.Errorf("%w: zaphttpserver %s missing ML-DSA public key", transport.ErrPurePQRequired, label)
	}
	if cert.IsCA != isCA {
		return fmt.Errorf("%w: zaphttpserver %s unexpected CA flag=%v (want %v)",
			transport.ErrPurePQRequired, label, cert.IsCA, isCA)
	}
	if isCA {
		if pub.Parameters() != mldsa.MLDSA65() && pub.Parameters() != mldsa.MLDSA87() {
			return fmt.Errorf("%w: zaphttpserver %s uses unsupported CA key parameters (want ML-DSA-65 or ML-DSA-87)",
				transport.ErrPurePQRequired, label)
		}
	} else if pub.Parameters() != mldsa.MLDSA65() {
		return fmt.Errorf("%w: zaphttpserver %s uses unsupported leaf key parameters (want ML-DSA-65)",
			transport.ErrPurePQRequired, label)
	}
	if cert.SignatureAlgorithm != x509.MLDSA65 && cert.SignatureAlgorithm != x509.MLDSA87 {
		return fmt.Errorf("%w: zaphttpserver %s uses signature %v, want ML-DSA-65/87",
			transport.ErrPurePQRequired, label, cert.SignatureAlgorithm)
	}
	return nil
}

func verifyPQTLSCert(cert tls.Certificate) error {
	if len(cert.Certificate) == 0 {
		if cert.Leaf != nil {
			return verifyStrictMLDSACert(cert.Leaf, false, "server leaf")
		}
		return fmt.Errorf("%w: zaphttpserver empty server certificate chain", transport.ErrPurePQRequired)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: zaphttpserver parse server cert[%d]: %v", transport.ErrPurePQRequired, i, err)
		}
		if err := verifyStrictMLDSACert(parsed, i > 0, fmt.Sprintf("server cert[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

func parsePurePQCAPool(caPEM []byte) (*x509.CertPool, error) {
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
			return nil, fmt.Errorf("%w: zaphttpserver parse CA cert[%d]: %v", transport.ErrPurePQRequired, found, err)
		}
		if err := verifyStrictMLDSACert(parsed, true, fmt.Sprintf("CA cert[%d]", found)); err != nil {
			return nil, err
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: zaphttpserver CA bundle contains no certificates", transport.ErrPurePQRequired)
	}
	return pool, nil
}

func readPEMOrFile(val, label string) ([]byte, error) {
	if strings.Contains(val, "-----BEGIN") {
		return []byte(val), nil
	}
	b, err := os.ReadFile(val)
	if err != nil {
		return nil, fmt.Errorf("zaphttpserver: read %s (%s): %w", label, val, err)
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

func (s *Server) handleStream(method uint32, init []byte, st transport.Stream) {
	s.mu.RLock()
	if s.draining {
		s.mu.RUnlock()
		return
	}
	s.inFlight.Add(1)
	s.mu.RUnlock()
	defer s.inFlight.Done()

	if method != MethodHTTP && method != MethodHTTPStream {
		sendSimpleResponse(st, http.StatusBadRequest, fmt.Sprintf("unsupported ZAP method %d", method))
		return
	}

	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)
	if err := zaphttp.UnmarshalRequest(init, freq); err != nil {
		sendSimpleResponse(st, http.StatusBadRequest, "malformed ZAP-HTTP request: "+err.Error())
		return
	}

	req, err := fasthttpToHTTPRequest(st.Context(), freq, method == MethodHTTPStream, st)
	if err != nil {
		sendSimpleResponse(st, http.StatusBadRequest, "invalid request URI: "+err.Error())
		return
	}
	defer func() { _ = req.Body.Close() }()

	rw := acquireStreamRW(st)
	defer releaseStreamRW(rw)

	func() {
		defer func() {
			if r := recover(); r != nil {
				if !rw.streamed {
					clear(rw.hdr)
					rw.hdr.Set("Content-Type", "text/plain; charset=utf-8")
					rw.status = http.StatusInternalServerError
					rw.wroteHeader = true
					rw.buf.Reset()
					_, _ = rw.buf.WriteString("internal server error")
				}
			}
		}()
		s.handler.ServeHTTP(rw, req)
	}()

	rw.finish()
}

func fasthttpToHTTPRequest(ctx context.Context, freq *fasthttp.Request, forceStreamBody bool, st transport.Stream) (*http.Request, error) {
	rawURI := string(freq.RequestURI())
	if rawURI == "" {
		rawURI = "/"
	}
	u, err := url.ParseRequestURI(rawURI)
	if err != nil {
		return nil, err
	}

	method := string(freq.Header.Method())
	if method == "" {
		method = http.MethodGet
	}

	hdr := make(http.Header, max(4, freq.Header.Len()))
	freq.Header.VisitAll(func(k, v []byte) {
		hdr.Add(string(k), string(v))
	})

	host := string(freq.Host())
	if host == "" {
		host = hdr.Get("Host")
	}
	if host == "" {
		host = u.Host
	}

	rawBody := freq.Body()
	streamBody := forceStreamBody
	if !streamBody && len(rawBody) == 0 {
		if v := strings.TrimSpace(hdr.Get(HeaderStreamBody)); v == "1" || strings.EqualFold(v, "true") {
			streamBody = true
		}
	}
	hdr.Del(HeaderStreamBody)

	var body io.ReadCloser
	var getBody func() (io.ReadCloser, error)
	contentLen := int64(len(rawBody))

	if streamBody {
		contentLen = -1
		if rawLen := strings.TrimSpace(hdr.Get(HeaderStreamContentLength)); rawLen != "" {
			if parsed, perr := strconv.ParseInt(rawLen, 10, 64); perr == nil && parsed >= 0 {
				contentLen = parsed
				if hdr.Get("Content-Length") == "" {
					hdr.Set("Content-Length", strconv.FormatInt(parsed, 10))
				}
			}
		}
		hdr.Del(HeaderStreamContentLength)
		body = &streamRequestBody{st: st, prefix: rawBody}
	} else {
		hdr.Del(HeaderStreamContentLength)
		if contentLen == 0 {
			body = http.NoBody
			getBody = noBodyGetBody
		} else {
			// Borrow freq.Body() directly for the lifetime of ServeHTTP
			// (freq is released via defer after ServeHTTP returns) to avoid
			// duplicating large PUT bodies in memory.
			body = io.NopCloser(bytes.NewReader(rawBody))
			getBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(rawBody)), nil }
			if hdr.Get("Content-Length") == "" {
				hdr.Set("Content-Length", strconv.FormatInt(contentLen, 10))
			}
		}
	}

	req := http.Request{
		Method:        method,
		URL:           u,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        hdr,
		Body:          body,
		GetBody:       getBody,
		ContentLength: contentLen,
		Host:          host,
		RequestURI:    rawURI,
		RemoteAddr:    "zap-pq-mtls",
	}
	return req.WithContext(ctx), nil
}

// streamRequestBody adapts inbound ZAP stream chunks onto an io.ReadCloser so
// large S3 PUT/POST uploads stream directly into the handler without buffering
// the full object in memory.
type streamRequestBody struct {
	st     transport.Stream
	prefix []byte
	cur    []byte
	closed bool
	eof    bool
}

func (r *streamRequestBody) Read(p []byte) (int, error) {
	if r.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	if len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	if len(r.cur) > 0 {
		n := copy(p, r.cur)
		r.cur = r.cur[n:]
		return n, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	for {
		chunk, err := r.st.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.eof = true
				return 0, io.EOF
			}
			return 0, err
		}
		if len(chunk) == 0 {
			continue
		}
		n := copy(p, chunk)
		if n < len(chunk) {
			r.cur = chunk[n:]
		}
		return n, nil
	}
}

func (r *streamRequestBody) Close() error {
	r.closed = true
	r.prefix = nil
	r.cur = nil
	return nil
}

func sendSimpleResponse(st transport.Stream, status int, body string) {
	fresp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(fresp)
	fresp.SetStatusCode(status)
	fresp.Header.SetContentType("text/plain; charset=utf-8")
	fresp.SetBodyString(body)
	if frame, err := zaphttp.MarshalResponse(fresp); err == nil {
		_ = st.Send(frame)
	}
}

// streamResponseWriter bridges net/http.ResponseWriter + http.Flusher onto a
// zap-proto.io/go transport.Stream. Small buffered responses are emitted as a
// single FrameResponse; explicit Flush() or bodies exceeding streamThreshold
// emit FrameResponseHead followed by chunk frames until stream EOF.
type streamResponseWriter struct {
	st          transport.Stream
	hdr         http.Header
	status      int
	wroteHeader bool
	streamed    bool
	buf         bytes.Buffer
	sendErr     error
}

var _ http.ResponseWriter = (*streamResponseWriter)(nil)
var _ http.Flusher = (*streamResponseWriter)(nil)

func (w *streamResponseWriter) Header() http.Header {
	return w.hdr
}

func (w *streamResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	// Ignore 1xx informational status codes on ZAP-HTTP responses.
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		return
	}
	w.status = code
	w.wroteHeader = true
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	if w.sendErr != nil {
		return 0, w.sendErr
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if w.streamed {
		if err := w.sendChunks(p); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	if w.buf.Len()+len(p) > streamThreshold {
		if err := w.startStream(); err != nil {
			return 0, err
		}
		if err := w.sendChunks(p); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

func (w *streamResponseWriter) Flush() {
	if w.sendErr != nil {
		return
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.streamed {
		_ = w.startStream()
		return
	}
	if w.buf.Len() > 0 {
		_ = w.sendChunks(w.buf.Bytes())
		w.buf.Reset()
	}
}

func (w *streamResponseWriter) startStream() error {
	if w.streamed {
		return w.sendErr
	}
	w.streamed = true
	if w.status == 0 {
		w.status = http.StatusOK
	}

	fresp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(fresp)
	applyHeaders(fresp, w.status, w.hdr, w.buf.Bytes())

	head, err := zaphttp.MarshalResponseHead(fresp)
	if err != nil {
		w.sendErr = err
		return err
	}
	if err := w.st.Send(head); err != nil {
		w.sendErr = err
		return err
	}
	if w.buf.Len() > 0 {
		if err := w.sendChunks(w.buf.Bytes()); err != nil {
			return err
		}
		w.buf.Reset()
	}
	return nil
}

func (w *streamResponseWriter) sendChunks(p []byte) error {
	for len(p) > 0 {
		n := len(p)
		if n > maxStreamChunk {
			n = maxStreamChunk
		}
		if err := w.st.Send(p[:n]); err != nil {
			w.sendErr = err
			return err
		}
		p = p[n:]
	}
	return nil
}

func (w *streamResponseWriter) finish() {
	if w.sendErr != nil {
		return
	}
	if w.streamed {
		if w.buf.Len() > 0 {
			_ = w.sendChunks(w.buf.Bytes())
			w.buf.Reset()
		}
		return
	}
	if !w.wroteHeader {
		w.status = http.StatusOK
	}

	fresp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(fresp)
	body := w.buf.Bytes()
	applyHeaders(fresp, w.status, w.hdr, body)
	if len(body) > 0 {
		fresp.SetBodyRaw(body)
	}

	if frame, err := zaphttp.MarshalResponse(fresp); err == nil {
		_ = w.st.Send(frame)
	}
}

func applyHeaders(fresp *fasthttp.Response, status int, hdr http.Header, body []byte) {
	fresp.SetStatusCode(status)
	hasCT := false
	for k, vals := range hdr {
		if !hasCT && (k == "Content-Type" || strings.EqualFold(k, "Content-Type")) {
			hasCT = true
		}
		if len(vals) == 1 {
			fresp.Header.Set(k, vals[0])
			continue
		}
		for i, v := range vals {
			if i == 0 {
				fresp.Header.Set(k, v)
			} else {
				fresp.Header.Add(k, v)
			}
		}
	}
	if !hasCT && len(body) > 0 && status != http.StatusNoContent && status != http.StatusNotModified {
		fresp.Header.SetContentType(http.DetectContentType(body))
	}
}

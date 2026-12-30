// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

// Package zaphttpserver serves an http.Handler (specifically Hanzo S3's
// s3api mux.Router) over a Strict Pure-PQ mTLS 1.3 ZAP listener
// (zap-proto.io/go v1.9.10, ALPN "zap-stream/1") with zero duplicated
// route handlers.
//
// Strict Pure-PQ is the default: TLS 1.3 with pure FIPS 203 ML-KEM-1024 key
// exchange, FIPS 204 ML-DSA-65 workload certificates (and ML-DSA-65/87 CA
// issuers) in mutual TLS, session tickets disabled, and ALPN "zap-stream/1".
// Hybrid (X25519MLKEM768) and legacy/classical (X25519/P-384/P-521, non-P-256
// certs) require explicit opt-in via HANZO_ALLOW_HYBRID_CRYPTO=true or
// HANZO_ALLOW_LEGACY_CRYPTO=true. NIST P-256 (tls.CurveP256,
// tls.SecP256r1MLKEM768, and elliptic.P256() ECDSA/ECDH leaf or CA certs) is
// strictly banned unconditionally under ALL modes.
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

// ErrP256Banned is returned whenever NIST P-256 (tls.CurveP256,
// tls.SecP256r1MLKEM768, or elliptic.P256() ECDSA/ECDH certificates) is
// encountered. P-256 is strictly banned under ALL crypto modes, including when
// HANZO_ALLOW_HYBRID_CRYPTO=true or HANZO_ALLOW_LEGACY_CRYPTO=true is set.
var ErrP256Banned = errors.New("zaphttpserver: NIST P-256 (CurveP256 / ECDSA P-256) is strictly banned")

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

// Listen binds cfg.Addr on TCP and starts serving cfg.Handler over mTLS 1.3
// ZAP ("zap-stream/1") using the active CryptoPolicy (Strict Pure-PQ by
// default; hybrid/legacy require explicit env opt-in; NIST P-256 is always
// banned). Fails closed if certificates are missing, invalid, P-256, or
// non-ML-DSA-65 under default Strict Pure-PQ.
func Listen(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		return nil, errors.New("zaphttpserver: listen address is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("zaphttpserver: handler is required")
	}
	policy := ResolveCryptoPolicy()
	tlsCfg, err := resolveServerTLS(cfg, policy)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("zaphttpserver: listen %s: %w", cfg.Addr, err)
	}
	return serveWithTLS(ln, cfg.Handler, tlsCfg, policy), nil
}

// Serve wraps an already-bound listener with mTLS 1.3 ZAP ("zap-stream/1")
// under the active CryptoPolicy and serves cfg.Handler. It takes ownership of ln.
func Serve(ln net.Listener, cfg Config) (*Server, error) {
	if ln == nil {
		return nil, errors.New("zaphttpserver: listener is required")
	}
	if cfg.Handler == nil {
		return nil, errors.New("zaphttpserver: handler is required")
	}
	policy := ResolveCryptoPolicy()
	tlsCfg, err := resolveServerTLS(cfg, policy)
	if err != nil {
		return nil, err
	}
	return serveWithTLS(ln, cfg.Handler, tlsCfg, policy), nil
}

func serveWithTLS(rawLn net.Listener, handler http.Handler, tlsCfg *tls.Config, policy CryptoPolicy) *Server {
	s := &Server{
		rawLn:   rawLn,
		handler: handler,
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

// LoadPurePQTLS loads a Strict Pure-PQ mTLS 1.3 server *tls.Config from file
// paths or inline PEM strings, falling back to S3_ZAP_TLS_*, HANZO_ZAP_TLS_*,
// and HANZO_PQ_TLS_DIR. Every workload cert must use FIPS 204 ML-DSA-65 and
// every CA cert must use ML-DSA-65 or ML-DSA-87.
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
	if err := validateTLSCert(pair, policy); err != nil {
		return nil, err
	}
	caPool, err := ParseCAPool(caPEM, policy)
	if err != nil {
		return nil, err
	}

	return hardenServerTLSWithPolicy(&tls.Config{
		Certificates: []tls.Certificate{pair},
		ClientCAs:    caPool,
	}, policy)
}

func resolveServerTLS(cfg Config, policy CryptoPolicy) (*tls.Config, error) {
	if cfg.TLSConfig != nil {
		return hardenServerTLSWithPolicy(cfg.TLSConfig, policy)
	}
	return loadServerTLSWithPolicy(cfg.CertFile, cfg.KeyFile, cfg.CAFile, policy)
}

// hardenServerTLS unconditionally enforces Strict Pure-PQ mTLS 1.3 (ML-KEM-1024
// + FIPS 204 ML-DSA-65 workload / ML-DSA-65/87 CA certs) and ALPN "zap-stream/1".
func hardenServerTLS(base *tls.Config) (*tls.Config, error) {
	return hardenServerTLSWithPolicy(base, CryptoPolicy{})
}

// hardenServerTLSWithPolicy enforces the active CryptoPolicy on a ZAP-HTTP
// mTLS 1.3 server config. Default is Strict Pure-PQ; hybrid/legacy require
// explicit opt-in; NIST P-256 curves and certificates are strictly banned
// unconditionally under ALL modes (both at load time and in
// VerifyPeerCertificate + VerifyConnection).
func hardenServerTLSWithPolicy(base *tls.Config, policy CryptoPolicy) (*tls.Config, error) {
	if base == nil {
		return nil, fmt.Errorf("%w: zaphttpserver requires non-nil TLS config", transport.ErrPurePQRequired)
	}
	if len(base.Certificates) == 0 && base.GetCertificate == nil && base.GetConfigForClient == nil {
		return nil, fmt.Errorf("%w: zaphttpserver requires server certificate", transport.ErrPurePQRequired)
	}
	if base.ClientCAs == nil {
		return nil, fmt.Errorf("%w: zaphttpserver requires ClientCAs for mTLS", transport.ErrPurePQRequired)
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
	c.NextProtos = []string{ALPN}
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
			return fmt.Errorf("%w: zaphttpserver negotiated TLS version 0x%04x, want TLS 1.3",
				transport.ErrPQRequired, cs.Version)
		}
		if err := policy.ValidateCurve(cs.CurveID); err != nil {
			return err
		}
		if cs.NegotiatedProtocol != ALPN {
			return fmt.Errorf("%w: zaphttpserver negotiated ALPN %q, want %q",
				transport.ErrPurePQRequired, cs.NegotiatedProtocol, ALPN)
		}
		if cs.DidResume || len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) == 0 {
			return fmt.Errorf("%w: zaphttpserver requires fresh verified mTLS peer identity",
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
			return fmt.Errorf("zaphttpserver parse peer cert[%d]: %w", i, err)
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
		return fmt.Errorf("%w: zaphttpserver nil %s", transport.ErrPurePQRequired, label)
	}
	// Unconditional NIST P-256 ban across ALL crypto modes (strict, hybrid, legacy).
	if isP256Cert(cert) {
		if policy.StrictPurePQ() {
			return fmt.Errorf("%w: %w: zaphttpserver %s uses banned NIST P-256 key",
				ErrP256Banned, transport.ErrPurePQRequired, label)
		}
		return fmt.Errorf("%w: zaphttpserver %s uses banned NIST P-256 key (P-256 is banned under all crypto modes)",
			ErrP256Banned, label)
	}
	if policy.StrictPurePQ() {
		return verifyStrictMLDSACert(cert, isCA, label)
	}
	return nil
}

// verifyStrictMLDSACert enforces FIPS 204 ML-DSA-65 for leaf identities and
// ML-DSA-65 (or ML-DSA-87 during CA rotation) for CA issuers, rejecting
// ML-DSA-44, ML-DSA-87 leaves, ECDSA, RSA, and Ed25519 certificates.
func verifyStrictMLDSACert(cert *x509.Certificate, isCA bool, label string) error {
	if cert == nil {
		return fmt.Errorf("%w: zaphttpserver nil %s", transport.ErrPurePQRequired, label)
	}
	if isP256Cert(cert) {
		return fmt.Errorf("%w: %w: zaphttpserver %s uses banned NIST P-256 key",
			ErrP256Banned, transport.ErrPurePQRequired, label)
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

func validateTLSCert(cert tls.Certificate, policy CryptoPolicy) error {
	if len(cert.Certificate) == 0 {
		if cert.Leaf != nil {
			return ValidateCert(cert.Leaf, false, "server leaf", policy)
		}
		return fmt.Errorf("%w: zaphttpserver empty server certificate chain", transport.ErrPurePQRequired)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: zaphttpserver parse server cert[%d]: %v", transport.ErrPurePQRequired, i, err)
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
			return nil, fmt.Errorf("%w: zaphttpserver parse CA cert[%d]: %v", transport.ErrPurePQRequired, found, err)
		}
		if err := ValidateCert(parsed, true, fmt.Sprintf("CA cert[%d]", found), policy); err != nil {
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

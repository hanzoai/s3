// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package zapserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/authz"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

type testPKI struct {
	dir        string
	caFile     string
	srvCert    string
	srvKey     string
	cliCert    tls.Certificate
	srvTLSCert tls.Certificate
	caPool     *x509.CertPool
}

func makeMLDSA65PKI(t *testing.T) testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "s3-native-zap-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", cn, "hanzo-pq-zap.internal"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		kDER, _ := x509.MarshalPKCS8PrivateKey(k)
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return cPEM, kPEM, pair
	}

	sCertPEM, sKeyPEM, srvPair := signLeaf(2, "s3-server", x509.ExtKeyUsageServerAuth)
	_, _, cliPair := signLeaf(3, "ingress-client", x509.ExtKeyUsageClientAuth)
	srvCert := filepath.Join(dir, "tls.crt")
	srvKey := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(srvCert, sCertPEM, 0o600); err != nil {
		t.Fatalf("write tls.crt: %v", err)
	}
	if err := os.WriteFile(srvKey, sKeyPEM, 0o600); err != nil {
		t.Fatalf("write tls.key: %v", err)
	}

	return testPKI{
		dir:        dir,
		caFile:     caFile,
		srvCert:    srvCert,
		srvKey:     srvKey,
		cliCert:    cliPair,
		srvTLSCert: srvPair,
		caPool:     pool,
	}
}

func makeECDSAPKI(t *testing.T, curve elliptic.Curve) testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa CA: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(10),
		Subject:               pkix.Name{CommonName: "ecdsa-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(ecdsa CA): %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, caPEM, 0o600)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		k, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatalf("ecdsa leaf %s: %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", cn},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		kDER, _ := x509.MarshalPKCS8PrivateKey(k)
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return cPEM, kPEM, pair
	}

	sCertPEM, sKeyPEM, srvPair := signLeaf(11, "s3-ecdsa", x509.ExtKeyUsageServerAuth)
	_, _, cliPair := signLeaf(12, "cli-ecdsa", x509.ExtKeyUsageClientAuth)
	srvCert := filepath.Join(dir, "tls.crt")
	srvKey := filepath.Join(dir, "tls.key")
	_ = os.WriteFile(srvCert, sCertPEM, 0o600)
	_ = os.WriteFile(srvKey, sKeyPEM, 0o600)

	return testPKI{
		dir:        dir,
		caFile:     caFile,
		srvCert:    srvCert,
		srvKey:     srvKey,
		cliCert:    cliPair,
		srvTLSCert: srvPair,
		caPool:     pool,
	}
}

func makeEd25519PKI(t *testing.T) testPKI {
	t.Helper()
	dir := t.TempDir()
	caPub, caPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519 CA: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(20),
		Subject:               pkix.Name{CommonName: "ed25519-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caPub, caPriv)
	if err != nil {
		t.Fatalf("CreateCertificate(ed25519 CA): %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, caPEM, 0o600)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("ed25519 leaf: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", cn},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, pub, caPriv)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		kDER, _ := x509.MarshalPKCS8PrivateKey(priv)
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return cPEM, kPEM, pair
	}

	sCertPEM, sKeyPEM, srvPair := signLeaf(21, "s3-ed25519", x509.ExtKeyUsageServerAuth)
	_, _, cliPair := signLeaf(22, "cli-ed25519", x509.ExtKeyUsageClientAuth)
	srvCert := filepath.Join(dir, "tls.crt")
	srvKey := filepath.Join(dir, "tls.key")
	_ = os.WriteFile(srvCert, sCertPEM, 0o600)
	_ = os.WriteFile(srvKey, sKeyPEM, 0o600)

	return testPKI{
		dir:        dir,
		caFile:     caFile,
		srvCert:    srvCert,
		srvKey:     srvKey,
		cliCert:    cliPair,
		srvTLSCert: srvPair,
		caPool:     pool,
	}
}

type testClient struct {
	conn *tls.Conn
	br   *bufio.Reader
	rbuf []byte
	wbuf []byte
}

func dialNativePQClient(t *testing.T, addr string, tlsCfg *tls.Config) *testClient {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, tlsCfg)
	if err != nil {
		t.Fatalf("tls.Dial(%s): %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &testClient{
		conn: conn,
		br:   bufio.NewReaderSize(conn, connReadBufSize),
	}
}

func (c *testClient) do(t *testing.T, req OpRequest) (resp OpResponse, body []byte, streamed bool) {
	t.Helper()
	_ = c.conn.SetDeadline(time.Now().Add(10 * time.Second))
	var err error
	c.wbuf, err = WriteFrame(c.conn, c.wbuf, BuildOpRequestBytes(req))
	if err != nil {
		t.Fatalf("WriteFrame(OpRequest): %v", err)
	}
	c.rbuf, err = ReadFrameInto(c.br, c.rbuf, DefaultMaxFrameSize)
	if err != nil {
		t.Fatalf("ReadFrameInto(OpResponse): %v", err)
	}
	msg, err := zaplib.Parse(c.rbuf)
	if err != nil {
		t.Fatalf("zap.Parse(OpResponse): %v", err)
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeOpResponse {
		t.Fatalf("response msgType = 0x%02x, want 0x%02x", mt, MsgTypeOpResponse)
	}
	resp, err = ReadOpResponse(msg)
	if err != nil {
		t.Fatalf("ReadOpResponse: %v", err)
	}
	if resp.EdgeFlags&EdgeFlagStreaming == 0 {
		return resp, append([]byte(nil), resp.Payload...), false
	}

	streamed = true
	var out bytes.Buffer
	out.Write(resp.Payload)
	for {
		c.rbuf, err = ReadFrameInto(c.br, c.rbuf, DefaultMaxFrameSize)
		if err != nil {
			t.Fatalf("ReadFrameInto(StreamFrame): %v", err)
		}
		fmsg, err := zaplib.Parse(c.rbuf)
		if err != nil {
			t.Fatalf("zap.Parse(StreamFrame): %v", err)
		}
		if mt := fmsg.Flags() >> 8; mt != MsgTypeStreamFrame {
			t.Fatalf("stream msgType = 0x%02x, want 0x%02x", mt, MsgTypeStreamFrame)
		}
		frame := ReadStreamFrame(fmsg)
		if len(frame.Data) > 0 {
			out.Write(frame.Data)
		}
		if frame.Flags&StreamFlagEnd != 0 {
			break
		}
	}
	return resp, out.Bytes(), streamed
}

func TestNativeBinaryPQZAP_HealthzAndPersistentReuse(t *testing.T) {
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")

	pki := makeMLDSA65PKI(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-S3-Proto", r.Proto)
		w.Header().Set("X-Seen-Host", r.Host)
		w.Header().Set("X-Seen-Org", r.Header.Get(authz.HeaderOrg))
		w.Header().Set("X-Seen-User", r.Header.Get(authz.HeaderUser))
		w.Header().Set("X-Seen-Admin", r.Header.Get(authz.HeaderUserAdmin))
		w.Header().Set("X-Seen-Perms", r.Header.Get(authz.HeaderUserPermissions))
		w.Header().Set("X-Seen-RL", r.Header.Get(HeaderEdgeRateLimitCharged))
		w.Header().Set("X-Seen-Query", r.URL.RawQuery)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/head-object", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "12345")
		w.Header().Set("ETag", `"abc123"`)
		w.WriteHeader(http.StatusOK)
	})

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.srvCert,
		KeyFile:  pki.srvKey,
		CAFile:   pki.caFile,
		Handler:  mux,
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cliTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.cliCert},
		RootCAs:      pki.caPool,
		ServerName:   "s3-server",
	})
	cli := dialNativePQClient(t, srv.Addr().String(), cliTLS)

	st := cli.conn.ConnectionState()
	if st.Version != tls.VersionTLS13 || st.CurveID != tls.MLKEM1024 {
		t.Fatalf("unexpected TLS state: version=0x%04x curve=%v", st.Version, st.CurveID)
	}
	if st.NegotiatedProtocol != "" {
		t.Fatalf("expected no zap-stream/1 ALPN, got %q", st.NegotiatedProtocol)
	}

	// 1. /healthz with typed OpRequest fields.
	resp, body, streamed := cli.do(t, OpRequest{
		OpID:        "GET /healthz?check=deep",
		TenantID:    "hanzo",
		UserID:      "u-42",
		IsAdmin:     true,
		Permissions: 7,
		EdgeFlags:   EdgeFlagRateLimitCharged,
		Headers:     []HeaderPair{{Key: "Host", Value: "s3.hanzo.svc:18902"}},
	})
	if resp.Status != http.StatusOK || streamed || string(body) != "ok" {
		t.Fatalf("/healthz: status=%d streamed=%v body=%q", resp.Status, streamed, string(body))
	}
	hdrs := map[string]string{}
	for _, kv := range resp.Headers {
		hdrs[kv.Key] = kv.Value
	}
	if hdrs["X-S3-Proto"] != "ZAP/1.0" || hdrs["X-Seen-Host"] != "s3.hanzo.svc:18902" ||
		hdrs["X-Seen-Org"] != "hanzo" || hdrs["X-Seen-User"] != "u-42" ||
		hdrs["X-Seen-Admin"] != "true" || hdrs["X-Seen-Perms"] != "7" ||
		hdrs["X-Seen-Rl"] != "1" || hdrs["X-Seen-Query"] != "check=deep" {
		t.Fatalf("unexpected echoed headers: %+v", hdrs)
	}

	// 2. Reuse the EXACT SAME persistent Pure-PQ TLS conn for PUT /echo.
	payload := bytes.Repeat([]byte("hanzo-s3-native-zap"), 500)
	resp, body, streamed = cli.do(t, OpRequest{
		OpID:    "PUT /echo",
		Payload: payload,
	})
	if resp.Status != http.StatusCreated || streamed || !bytes.Equal(body, payload) {
		t.Fatalf("PUT /echo: status=%d streamed=%v len=%d want=%d", resp.Status, streamed, len(body), len(payload))
	}

	// 3. Reuse the same conn for HEAD /head-object (must preserve Content-Length with empty payload).
	resp, body, streamed = cli.do(t, OpRequest{OpID: "HEAD /head-object"})
	if resp.Status != http.StatusOK || streamed || len(body) != 0 {
		t.Fatalf("HEAD: status=%d streamed=%v len=%d", resp.Status, streamed, len(body))
	}
	foundCL := ""
	for _, kv := range resp.Headers {
		if kv.Key == "Content-Length" {
			foundCL = kv.Value
		}
	}
	if foundCL != "12345" {
		t.Fatalf("HEAD Content-Length = %q, want 12345", foundCL)
	}
}

func TestNativeBinaryPQZAP_StreamingLargeResponseAndFlush(t *testing.T) {
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")

	pki := makeMLDSA65PKI(t)
	bigPayload := make([]byte, 256<<10+777)
	for i := range bigPayload {
		bigPayload[i] = byte((i*31 + 7) & 0xff)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/large", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(bigPayload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bigPayload)
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		for i := 0; i < 3; i++ {
			_, _ = w.Write([]byte("data: chunk-" + strconv.Itoa(i) + "\n\n"))
			f.Flush()
		}
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.srvCert,
		KeyFile:  pki.srvKey,
		CAFile:   pki.caFile,
		Handler:  mux,
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cliTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.cliCert},
		RootCAs:      pki.caPool,
		ServerName:   "s3-server",
	})
	cli := dialNativePQClient(t, srv.Addr().String(), cliTLS)

	// 1. Auto-promoted >64 KiB streaming response.
	resp, got, streamed := cli.do(t, OpRequest{OpID: "GET /large", StreamID: "s-1"})
	if resp.Status != http.StatusOK || !streamed || !bytes.Equal(got, bigPayload) {
		t.Fatalf("GET /large: status=%d streamed=%v len=%d want=%d", resp.Status, streamed, len(got), len(bigPayload))
	}

	// 2. Explicit Flush() streaming on same persistent connection.
	resp, got, streamed = cli.do(t, OpRequest{OpID: "GET /sse", StreamID: "s-2"})
	wantSSE := "data: chunk-0\n\ndata: chunk-1\n\ndata: chunk-2\n\n"
	if resp.Status != http.StatusOK || !streamed || string(got) != wantSSE {
		t.Fatalf("GET /sse: status=%d streamed=%v body=%q", resp.Status, streamed, string(got))
	}

	// 3. Subsequent unary /healthz on the same connection proves clean pool reuse after streaming.
	resp, got, streamed = cli.do(t, OpRequest{OpID: "GET /healthz"})
	if resp.Status != http.StatusOK || streamed || string(got) != "ok" {
		t.Fatalf("post-stream /healthz: status=%d streamed=%v body=%q", resp.Status, streamed, string(got))
	}
}

func TestNativeBinaryPQZAP_FailClosedRejectsClassicalP256UnauthAndPlaintext(t *testing.T) {
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")

	pki := makeMLDSA65PKI(t)
	untrustedPKI := makeMLDSA65PKI(t)
	p256PKI := makeECDSAPKI(t, elliptic.P256())

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.srvCert,
		KeyFile:  pki.srvKey,
		CAFile:   pki.caFile,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}),
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	addr := srv.Addr().String()
	cases := []struct {
		name string
		cfg  *tls.Config
	}{
		{
			name: "classical-X25519",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{pki.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3-server",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.X25519},
			},
		},
		{
			name: "banned-P256-curve",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{pki.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3-server",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.CurveP256},
			},
		},
		{
			name: "banned-SecP256r1MLKEM768",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{pki.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3-server",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.SecP256r1MLKEM768},
			},
		},
		{
			name: "hybrid-X25519MLKEM768-rejected-under-default-strict-pq",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{pki.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3-server",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
			},
		},
		{
			name: "unauthenticated-no-client-cert",
			cfg: &tls.Config{
				RootCAs:          pki.caPool,
				ServerName:       "s3-server",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.MLKEM1024},
			},
		},
		{
			name: "untrusted-ca-client-cert",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{untrustedPKI.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3-server",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.MLKEM1024},
			},
		},
		{
			name: "p256-client-cert",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{p256PKI.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3-server",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.MLKEM1024},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, tc.cfg)
			if derr == nil {
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				_, _ = WriteFrame(c, nil, BuildOpRequestBytes(OpRequest{OpID: "GET /healthz"}))
				buf := make([]byte, 32)
				n, rerr := c.Read(buf)
				_ = c.Close()
				if rerr == nil && n > 0 {
					t.Fatalf("%s: expected fail-closed rejection, but read %d bytes", tc.name, n)
				}
			}
		})
	}

	// Plaintext HTTP probe must never receive an HTTP response.
	raw, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("tcp dial: %v", err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = raw.Write([]byte("GET /healthz HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	got, _ := io.ReadAll(raw)
	if bytes.Contains(got, []byte("HTTP/1.1")) {
		t.Fatalf("plaintext HTTP succeeded on native PQ ZAP port: %q", string(got))
	}
}

func TestNativeBinaryPQZAP_P256BannedEvenWithLegacyOptIn(t *testing.T) {
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "true")
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "true")

	p256PKI := makeECDSAPKI(t, elliptic.P256())
	if _, err := LoadServerTLS(p256PKI.srvCert, p256PKI.srvKey, p256PKI.caFile); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("LoadServerTLS(P-256) with legacy opt-in = %v, want ErrP256Banned", err)
	}

	// Ed25519 certs + X25519 allowed ONLY under explicit legacy opt-in, while P-256 curve stays banned.
	edPKI := makeEd25519PKI(t)
	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: edPKI.srvCert,
		KeyFile:  edPKI.srvKey,
		CAFile:   edPKI.caFile,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("legacy-ok"))
		}),
	})
	if err != nil {
		t.Fatalf("Listen(Ed25519 under legacy opt-in): %v", err)
	}
	defer func() { _ = srv.Close() }()

	// P-256 curve MUST STILL FAIL even under HANZO_ALLOW_LEGACY_CRYPTO=true.
	c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", srv.Addr().String(), &tls.Config{
		Certificates:     []tls.Certificate{edPKI.cliCert},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3-ed25519",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
	})
	if derr == nil {
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = WriteFrame(c, nil, BuildOpRequestBytes(OpRequest{OpID: "GET /healthz"}))
		buf := make([]byte, 32)
		n, rerr := c.Read(buf)
		_ = c.Close()
		if rerr == nil && n > 0 {
			t.Fatalf("P-256 curve must stay banned even with HANZO_ALLOW_LEGACY_CRYPTO=true")
		}
	}

	// X25519 works under explicit legacy opt-in.
	cli := dialNativePQClient(t, srv.Addr().String(), &tls.Config{
		Certificates:     []tls.Certificate{edPKI.cliCert},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3-ed25519",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	})
	resp, body, _ := cli.do(t, OpRequest{OpID: "GET /healthz"})
	if resp.Status != http.StatusOK || string(body) != "legacy-ok" {
		t.Fatalf("legacy X25519 request: status=%d body=%q", resp.Status, string(body))
	}
}

func TestNativeBinaryPQZAP_HanzoPQTlsDirAndGracefulShutdown(t *testing.T) {
	origDefault := defaultPQTLSPath
	t.Cleanup(func() { defaultPQTLSPath = origDefault })
	defaultPQTLSPath = filepath.Join(t.TempDir(), "nonexistent")

	for _, k := range []string{
		"S3_ZAP_TLS_CERT", "S3_ZAP_TLS_KEY", "S3_ZAP_TLS_CA",
		"HANZO_ZAP_TLS_CERT", "HANZO_ZAP_TLS_KEY", "HANZO_ZAP_TLS_CA",
		"HANZO_PQ_TLS_DIR", "HANZO_ALLOW_HYBRID_CRYPTO", "HANZO_ALLOW_LEGACY_CRYPTO",
	} {
		t.Setenv(k, "")
	}

	if HasPQTLSBundle() {
		t.Fatal("HasPQTLSBundle() = true with missing dirs, want false")
	}
	if _, err := LoadServerTLS("", "", ""); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("LoadServerTLS(no certs) = %v, want ErrPurePQRequired", err)
	}

	pki := makeMLDSA65PKI(t)
	t.Setenv("HANZO_PQ_TLS_DIR", pki.dir)
	if !HasPQTLSBundle() {
		t.Fatal("HasPQTLSBundle() = false with staged HANZO_PQ_TLS_DIR, want true")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	srv, err := Listen(Config{
		Addr: "127.0.0.1:0",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/slow") {
				close(entered)
				<-release
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("done"))
		}),
	})
	if err != nil {
		t.Fatalf("Listen(HANZO_PQ_TLS_DIR): %v", err)
	}

	cliTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.cliCert},
		RootCAs:      pki.caPool,
		ServerName:   "s3-server",
	})
	cli := dialNativePQClient(t, srv.Addr().String(), cliTLS)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, body, _ := cli.do(t, OpRequest{OpID: "GET /slow"})
		if resp.Status != http.StatusOK || string(body) != "done" {
			t.Errorf("slow request: status=%d body=%q", resp.Status, string(body))
		}
	}()

	<-entered
	shutDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutDone <- srv.Shutdown(ctx)
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if err := <-shutDone; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package zaphttpserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"
)

type testMLDSAPKI struct {
	dir        string
	caFile     string
	serverCert string
	serverKey  string
	clientCert string
	clientKey  string
	caPool     *x509.CertPool
	serverTLS  tls.Certificate
	clientTLS  tls.Certificate
}

func makeMLDSA65PKI(t *testing.T) testMLDSAPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "s3-zap-http-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", "s3.hanzo.svc.cluster.local", "hanzo-pq-zap.internal"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, key.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey(%s): %v", cn, err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return cPEM, kPEM, pair
	}

	sCertPEM, sKeyPEM, sPair := signLeaf(2, "s3-server", x509.ExtKeyUsageServerAuth)
	cCertPEM, cKeyPEM, cPair := signLeaf(3, "ingress-client", x509.ExtKeyUsageClientAuth)

	sCertFile := filepath.Join(dir, "tls.crt")
	sKeyFile := filepath.Join(dir, "tls.key")
	cCertFile := filepath.Join(dir, "client.crt")
	cKeyFile := filepath.Join(dir, "client.key")
	for path, data := range map[string][]byte{
		sCertFile: sCertPEM,
		sKeyFile:  sKeyPEM,
		cCertFile: cCertPEM,
		cKeyFile:  cKeyPEM,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	return testMLDSAPKI{
		dir:        dir,
		caFile:     caFile,
		serverCert: sCertFile,
		serverKey:  sKeyFile,
		clientCert: cCertFile,
		clientKey:  cKeyFile,
		caPool:     caPool,
		serverTLS:  sPair,
		clientTLS:  cPair,
	}
}

func makeP256Cert(t *testing.T, cn string) (certFile, keyFile, caFile string, pair tls.Certificate, pool *x509.CertPool) {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost", "s3.hanzo.svc.cluster.local"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatalf("CreateCertificate(P256): %v", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey(P256): %v", err)
	}
	cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	caFile = filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(certFile, cPEM, 0o600)
	_ = os.WriteFile(keyFile, kPEM, 0o600)
	_ = os.WriteFile(caFile, cPEM, 0o600)
	pair, err = tls.X509KeyPair(cPEM, kPEM)
	if err != nil {
		t.Fatalf("X509KeyPair(P256): %v", err)
	}
	pool = x509.NewCertPool()
	pool.AppendCertsFromPEM(cPEM)
	return certFile, keyFile, caFile, pair, pool
}

func dialPurePQClient(t *testing.T, addr string, pki testMLDSAPKI) transport.Conn {
	t.Helper()
	cfg := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.clientTLS},
		RootCAs:      pki.caPool,
		ServerName:   "s3.hanzo.svc.cluster.local",
		NextProtos:   []string{ALPN},
	})
	conn, err := transport.DialPurePQ("tcp", addr, cfg)
	if err != nil {
		t.Fatalf("DialPurePQ: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := conn.TLS()
	if err := transport.VerifyPurePQTLSState(st); err != nil {
		t.Fatalf("VerifyPurePQTLSState: %v", err)
	}
	if st.CurveID != tls.MLKEM1024 {
		t.Fatalf("negotiated curve = %v, want MLKEM1024", st.CurveID)
	}
	if st.NegotiatedProtocol != ALPN {
		t.Fatalf("negotiated ALPN = %q, want %q", st.NegotiatedProtocol, ALPN)
	}
	return conn
}

func recvZAPResponse(t *testing.T, st transport.Stream) (int, http.Header, []byte, bool) {
	t.Helper()
	head, err := st.Recv()
	if err != nil {
		t.Fatalf("Recv head: %v", err)
	}
	ft, err := zaphttp.FrameTypeOf(head)
	if err != nil {
		t.Fatalf("FrameTypeOf: %v", err)
	}
	fresp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(fresp)

	if ft == zaphttp.FrameResponseHead {
		if err := zaphttp.UnmarshalResponseHead(head, fresp); err != nil {
			t.Fatalf("UnmarshalResponseHead: %v", err)
		}
		hdr := make(http.Header)
		fresp.Header.VisitAll(func(k, v []byte) { hdr.Add(string(k), string(v)) })
		var out bytes.Buffer
		for {
			chunk, rerr := st.Recv()
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				t.Fatalf("Recv stream chunk: %v", rerr)
			}
			out.Write(chunk)
		}
		return fresp.StatusCode(), hdr, out.Bytes(), true
	}

	if err := zaphttp.UnmarshalResponse(head, fresp); err != nil {
		t.Fatalf("UnmarshalResponse: %v", err)
	}
	hdr := make(http.Header)
	fresp.Header.VisitAll(func(k, v []byte) { hdr.Add(string(k), string(v)) })
	return fresp.StatusCode(), hdr, append([]byte(nil), fresp.Body()...), false
}

func zapRequest(t *testing.T, conn transport.Conn, method, host, uri string, headers map[string]string, body []byte) (int, http.Header, []byte, bool) {
	t.Helper()
	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)
	freq.Header.SetMethod(method)
	freq.SetRequestURI(uri)
	if host != "" {
		freq.Header.SetHost(host)
	}
	for k, v := range headers {
		freq.Header.Set(k, v)
	}
	if len(body) > 0 {
		freq.SetBodyRaw(body)
	}
	reqFrame, err := zaphttp.MarshalRequest(freq)
	if err != nil {
		t.Fatalf("MarshalRequest: %v", err)
	}
	st, err := conn.OpenStream(MethodHTTP, reqFrame)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer func() { _ = st.CloseSend() }()

	return recvZAPResponse(t, st)
}

func zapStreamUpload(t *testing.T, conn transport.Conn, methodOrdinal uint32, httpMethod, host, uri string, headers map[string]string, payload []byte, chunkSize int) (int, http.Header, []byte, bool) {
	t.Helper()
	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)
	freq.Header.SetMethod(httpMethod)
	freq.SetRequestURI(uri)
	if host != "" {
		freq.Header.SetHost(host)
	}
	for k, v := range headers {
		freq.Header.Set(k, v)
	}
	reqFrame, err := zaphttp.MarshalRequest(freq)
	if err != nil {
		t.Fatalf("MarshalRequest: %v", err)
	}
	st, err := conn.OpenStream(methodOrdinal, reqFrame)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	for off := 0; off < len(payload); off += chunkSize {
		end := off + chunkSize
		if end > len(payload) {
			end = len(payload)
		}
		if err := st.Send(payload[off:end]); err != nil {
			t.Fatalf("st.Send(%d..%d): %v", off, end, err)
		}
	}
	if err := st.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	return recvZAPResponse(t, st)
}

func TestServer_PurePQmTLS_S3UnaryAndStreamingBodies(t *testing.T) {
	pki := makeMLDSA65PKI(t)
	largeObject := bytes.Repeat([]byte("hanzo-s3-pq-zap-object-chunk-0123456789abcdef"), 6000) // ~270 KiB > 128 KiB

	var storeMu sync.RWMutex
	objects := map[string][]byte{}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/bucket/", func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := sha256.Sum256(body)
			etag := `"` + hex.EncodeToString(sum[:16]) + `"`
			storeMu.Lock()
			objects[key] = body
			storeMu.Unlock()
			w.Header().Set("ETag", etag)
			w.Header().Set("X-Observed-Content-Length", strconv.FormatInt(r.ContentLength, 10))
			w.Header().Set("X-Observed-Host", r.Host)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			storeMu.RLock()
			data, ok := objects[key]
			storeMu.RUnlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/stream-sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for i := 0; i < 4; i++ {
			_, _ = fmt.Fprintf(w, "data: event-%d\n\n", i)
			flusher.Flush()
		}
	})
	mux.HandleFunc("/panic", func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.serverCert,
		KeyFile:  pki.serverKey,
		CAFile:   pki.caFile,
		Handler:  mux,
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	conn := dialPurePQClient(t, srv.Addr().String(), pki)

	// 1. /healthz probe.
	status, _, _, streamed := zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/healthz", nil, nil)
	if status != http.StatusOK || streamed {
		t.Fatalf("GET /healthz: status=%d streamed=%v", status, streamed)
	}

	// 2. Large (>128 KiB) unary PUT + automatic streaming GET (>64 KiB).
	status, hdr, _, streamed := zapRequest(t, conn, http.MethodPut, "s3.hanzo.ai", "/bucket/unary-270k.bin", map[string]string{
		"Authorization": "AWS4-HMAC-SHA256 Credential=test",
	}, largeObject)
	if status != http.StatusOK || streamed {
		t.Fatalf("PUT unary 270KiB: status=%d streamed=%v", status, streamed)
	}
	if hdr.Get("X-Observed-Host") != "s3.hanzo.ai" {
		t.Fatalf("Host = %q, want s3.hanzo.ai", hdr.Get("X-Observed-Host"))
	}
	if hdr.Get("X-Observed-Content-Length") != strconv.Itoa(len(largeObject)) {
		t.Fatalf("ContentLength = %q, want %d", hdr.Get("X-Observed-Content-Length"), len(largeObject))
	}

	status, _, body, streamed := zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/bucket/unary-270k.bin", nil, nil)
	if status != http.StatusOK || !streamed || !bytes.Equal(body, largeObject) {
		t.Fatalf("GET 270KiB: status=%d streamed=%v len=%d want=%d", status, streamed, len(body), len(largeObject))
	}

	// 3. Large (>128 KiB) streamed PUT via MethodHTTPStream (32 KiB chunks) -> streaming GET.
	status, hdr, _, _ = zapStreamUpload(t, conn, MethodHTTPStream, http.MethodPut, "s3.hanzo.ai", "/bucket/stream-method-270k.bin", map[string]string{
		HeaderStreamContentLength: strconv.Itoa(len(largeObject)),
	}, largeObject, 32<<10)
	if status != http.StatusOK {
		t.Fatalf("PUT MethodHTTPStream: status=%d", status)
	}
	if hdr.Get("X-Observed-Content-Length") != strconv.Itoa(len(largeObject)) {
		t.Fatalf("streamed ContentLength = %q, want %d", hdr.Get("X-Observed-Content-Length"), len(largeObject))
	}
	status, _, body, streamed = zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/bucket/stream-method-270k.bin", nil, nil)
	if status != http.StatusOK || !streamed || !bytes.Equal(body, largeObject) {
		t.Fatalf("GET stream-method 270KiB: status=%d streamed=%v len=%d", status, streamed, len(body))
	}

	// 4. Large (>128 KiB) streamed PUT via MethodHTTP + X-Zap-Stream-Body: 1.
	status, hdr, _, _ = zapStreamUpload(t, conn, MethodHTTP, http.MethodPut, "s3.hanzo.ai", "/bucket/stream-header-270k.bin", map[string]string{
		HeaderStreamBody: "1",
	}, largeObject, 17<<10)
	if status != http.StatusOK {
		t.Fatalf("PUT X-Zap-Stream-Body: status=%d", status)
	}
	if hdr.Get("X-Observed-Content-Length") != "-1" {
		t.Fatalf("unknown-length stream ContentLength = %q, want -1", hdr.Get("X-Observed-Content-Length"))
	}
	status, _, body, streamed = zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/bucket/stream-header-270k.bin", nil, nil)
	if status != http.StatusOK || !streamed || !bytes.Equal(body, largeObject) {
		t.Fatalf("GET stream-header 270KiB: status=%d streamed=%v len=%d", status, streamed, len(body))
	}

	// 5. Explicit Flusher streaming.
	status, _, body, streamed = zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/stream-sse", nil, nil)
	wantSSE := "data: event-0\n\ndata: event-1\n\ndata: event-2\n\ndata: event-3\n\n"
	if status != http.StatusOK || !streamed || string(body) != wantSSE {
		t.Fatalf("SSE: status=%d streamed=%v body=%q", status, streamed, string(body))
	}

	// 6. Panic recovery keeps the multiplexed connection alive.
	status, _, _, _ = zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/panic", nil, nil)
	if status != http.StatusInternalServerError {
		t.Fatalf("panic status = %d, want 500", status)
	}
	status, _, _, _ = zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/healthz", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("post-panic /healthz status = %d, want 200", status)
	}

	// 7. Concurrent multiplexed streams over one Pure-PQ connection.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("/bucket/concurrent-%d.bin", idx)
			data := bytes.Repeat([]byte{byte(idx + 1)}, 1024)
			stCode, _, _, _ := zapRequest(t, conn, http.MethodPut, "s3.hanzo.ai", key, nil, data)
			if stCode != http.StatusOK {
				errCh <- fmt.Errorf("PUT %d: status=%d", idx, stCode)
				return
			}
			stCode, _, got, _ := zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", key, nil, nil)
			if stCode != http.StatusOK || !bytes.Equal(got, data) {
				errCh <- fmt.Errorf("GET %d: status=%d len=%d", idx, stCode, len(got))
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestServer_RejectsDowngradeAndClassicalTLS(t *testing.T) {
	pki := makeMLDSA65PKI(t)
	p256Cert, p256Key, p256CA, p256Pair, _ := makeP256Cert(t, "classical-p256")
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})

	// 1. Server MUST refuse classical P-256 server cert.
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: p256Cert,
		KeyFile:  p256Key,
		CAFile:   pki.caFile,
		Handler:  okHandler,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Listen(P-256 server cert) = %v, want ErrPurePQRequired", err)
	}

	// 2. Server MUST refuse classical P-256 CA cert.
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.serverCert,
		KeyFile:  pki.serverKey,
		CAFile:   p256CA,
		Handler:  okHandler,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Listen(P-256 CA cert) = %v, want ErrPurePQRequired", err)
	}

	// 3. Server MUST refuse missing TLS material (zero plaintext fallback).
	for _, k := range []string{
		"S3_ZAP_TLS_CERT", "S3_ZAP_TLS_KEY", "S3_ZAP_TLS_CA",
		"HANZO_ZAP_TLS_CERT", "HANZO_ZAP_TLS_KEY", "HANZO_ZAP_TLS_CA",
		"HANZO_PQ_TLS_DIR",
	} {
		t.Setenv(k, "")
	}
	if _, err := Listen(Config{
		Addr:    "127.0.0.1:0",
		Handler: okHandler,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Listen(no TLS) = %v, want ErrPurePQRequired", err)
	}

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.serverCert,
		KeyFile:  pki.serverKey,
		CAFile:   pki.caFile,
		Handler:  okHandler,
	})
	if err != nil {
		t.Fatalf("Listen(Pure-PQ): %v", err)
	}
	defer func() { _ = srv.Close() }()
	addr := srv.Addr().String()

	assertHandshakeRejected := func(name string, cfg *tls.Config) {
		t.Helper()
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, cfg)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Write([]byte("probe"))
		buf := make([]byte, 16)
		if n, rerr := c.Read(buf); rerr == nil && n > 0 {
			t.Fatalf("%s: expected rejection, but read %d bytes", name, n)
		}
	}

	// 4. Classical P-256 curve rejected.
	assertHandshakeRejected("classical-P256-curve", &tls.Config{
		Certificates:     []tls.Certificate{pki.clientTLS},
		RootCAs:          pki.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
		NextProtos:       []string{ALPN},
	})

	// 5. Hybrid X25519MLKEM768 rejected (Pure-PQ requires MLKEM1024).
	assertHandshakeRejected("hybrid-X25519MLKEM768", &tls.Config{
		Certificates:     []tls.Certificate{pki.clientTLS},
		RootCAs:          pki.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		NextProtos:       []string{ALPN},
	})

	// 6. Missing mTLS client certificate rejected.
	assertHandshakeRejected("missing-client-cert", &tls.Config{
		RootCAs:          pki.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		NextProtos:       []string{ALPN},
	})

	// 7. Classical P-256 client certificate rejected.
	assertHandshakeRejected("classical-P256-client-cert", &tls.Config{
		Certificates:     []tls.Certificate{p256Pair},
		RootCAs:          pki.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		NextProtos:       []string{ALPN},
	})

	// 8. Missing ALPN "zap-stream/1" rejected.
	assertHandshakeRejected("missing-ALPN", &tls.Config{
		Certificates:     []tls.Certificate{pki.clientTLS},
		RootCAs:          pki.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})

	// 9. Plaintext HTTP/1.1 TCP downgrade rejected.
	raw, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("tcp dial: %v", err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = raw.Write([]byte("GET /healthz HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	respBytes, _ := io.ReadAll(raw)
	if bytes.Contains(respBytes, []byte("HTTP/1.1")) || bytes.Contains(respBytes, []byte("ok")) {
		t.Fatalf("plaintext HTTP downgrade succeeded: %q", string(respBytes))
	}
}

func TestServer_GracefulShutdown(t *testing.T) {
	pki := makeMLDSA65PKI(t)
	started := make(chan struct{})
	release := make(chan struct{})

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.serverCert,
		KeyFile:  pki.serverKey,
		CAFile:   pki.caFile,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("drained-ok"))
		}),
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	conn := dialPurePQClient(t, srv.Addr().String(), pki)

	resCh := make(chan string, 1)
	go func() {
		status, _, body, _ := zapRequest(t, conn, http.MethodGet, "s3.hanzo.ai", "/slow", nil, nil)
		resCh <- fmt.Sprintf("%d:%s", status, string(body))
	}()

	<-started

	shutdownErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr <- srv.Shutdown(ctx)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, derr := net.DialTimeout("tcp", srv.Addr().String(), 50*time.Millisecond)
		if derr != nil {
			break
		}
		_ = c.Close()
		time.Sleep(10 * time.Millisecond)
	}

	close(release)
	if got := <-resCh; got != "200:drained-ok" {
		t.Fatalf("in-flight request = %q, want 200:drained-ok", got)
	}
	if err := <-shutdownErr; err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
}

func TestLoadPurePQTLS_FromDirAndEnv(t *testing.T) {
	pki := makeMLDSA65PKI(t)
	for _, k := range []string{
		"S3_ZAP_TLS_CERT", "S3_ZAP_TLS_KEY", "S3_ZAP_TLS_CA",
		"HANZO_ZAP_TLS_CERT", "HANZO_ZAP_TLS_KEY", "HANZO_ZAP_TLS_CA",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("HANZO_PQ_TLS_DIR", pki.dir)

	cfg, err := LoadPurePQTLS("", "", "")
	if err != nil {
		t.Fatalf("LoadPurePQTLS(HANZO_PQ_TLS_DIR): %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS13 || len(cfg.CurvePreferences) != 1 || cfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("unexpected TLS config: min=0x%x curves=%v", cfg.MinVersion, cfg.CurvePreferences)
	}
	if len(cfg.NextProtos) != 1 || cfg.NextProtos[0] != ALPN {
		t.Fatalf("unexpected NextProtos: %v", cfg.NextProtos)
	}

	// Verify S3_ZAP_TLS_* takes precedence over HANZO_PQ_TLS_DIR.
	t.Setenv("HANZO_PQ_TLS_DIR", "/nonexistent-dir")
	t.Setenv("S3_ZAP_TLS_CERT", pki.serverCert)
	t.Setenv("S3_ZAP_TLS_KEY", pki.serverKey)
	t.Setenv("S3_ZAP_TLS_CA", pki.caFile)
	if _, err := LoadPurePQTLS("", "", ""); err != nil {
		t.Fatalf("LoadPurePQTLS(S3_ZAP_TLS_*): %v", err)
	}
}

func TestServer_RejectsNonMLDSA65Certs(t *testing.T) {
	dir := t.TempDir()
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	makePKI := func(caParam, leafParam mldsa.Parameters) (caPEM, leafPEM, keyPEM []byte, caCert *x509.Certificate, caKey *mldsa.PrivateKey) {
		var err error
		caKey, err = mldsa.GenerateKey(caParam)
		if err != nil {
			t.Fatalf("GenerateKey(CA): %v", err)
		}
		caTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(10),
			Subject:               pkix.Name{CommonName: "test-ca"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.PublicKey(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(CA): %v", err)
		}
		caCert, err = x509.ParseCertificate(caDER)
		if err != nil {
			t.Fatalf("ParseCertificate(CA): %v", err)
		}
		leafKey, err := mldsa.GenerateKey(leafParam)
		if err != nil {
			t.Fatalf("GenerateKey(leaf): %v", err)
		}
		leafTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(11),
			Subject:               pkix.Name{CommonName: "test-leaf"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			DNSNames:              []string{"localhost", "s3.hanzo.svc.cluster.local"},
			IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
			BasicConstraintsValid: true,
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.PublicKey(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(leaf): %v", err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
		}
		caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
		leafPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
		keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		return caPEM, leafPEM, keyPEM, caCert, caKey
	}

	ca44, leaf44, key44, _, _ := makePKI(mldsa.MLDSA44(), mldsa.MLDSA44())
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: string(leaf44),
		KeyFile:  string(key44),
		CAFile:   string(ca44),
		Handler:  okHandler,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Listen(ML-DSA-44) = %v, want ErrPurePQRequired", err)
	}

	ca65, leaf87, key87, ca65Cert, ca65Key := makePKI(mldsa.MLDSA65(), mldsa.MLDSA87())
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: string(leaf87),
		KeyFile:  string(key87),
		CAFile:   string(ca65),
		Handler:  okHandler,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("Listen(ML-DSA-87 leaf) = %v, want ErrPurePQRequired", err)
	}

	// Valid ML-DSA-65 server must reject ML-DSA-44 and ML-DSA-87 client certs.
	srvKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("GenerateKey(srv): %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(12),
		Subject:               pkix.Name{CommonName: "s3.hanzo.svc.cluster.local"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{"localhost", "s3.hanzo.svc.cluster.local"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, ca65Cert, srvKey.PublicKey(), ca65Key)
	if err != nil {
		t.Fatalf("CreateCertificate(srv): %v", err)
	}
	srvKeyDER, _ := x509.MarshalPKCS8PrivateKey(srvKey)
	srvCertFile := filepath.Join(dir, "srv.crt")
	srvKeyFile := filepath.Join(dir, "srv.key")
	ca65File := filepath.Join(dir, "ca65.crt")
	_ = os.WriteFile(srvCertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}), 0o600)
	_ = os.WriteFile(srvKeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: srvKeyDER}), 0o600)
	_ = os.WriteFile(ca65File, ca65, 0o600)

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: srvCertFile,
		KeyFile:  srvKeyFile,
		CAFile:   ca65File,
		Handler:  okHandler,
	})
	if err != nil {
		t.Fatalf("Listen(valid ML-DSA-65): %v", err)
	}
	defer func() { _ = srv.Close() }()

	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(ca65)

	for _, tc := range []struct {
		name  string
		param mldsa.Parameters
	}{
		{"ML-DSA-44-client", mldsa.MLDSA44()},
		{"ML-DSA-87-client", mldsa.MLDSA87()},
	} {
		cliKey, err := mldsa.GenerateKey(tc.param)
		if err != nil {
			t.Fatalf("%s keygen: %v", tc.name, err)
		}
		cliTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(20),
			Subject:               pkix.Name{CommonName: tc.name},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			BasicConstraintsValid: true,
		}
		cliDER, err := x509.CreateCertificate(rand.Reader, cliTmpl, ca65Cert, cliKey.PublicKey(), ca65Key)
		if err != nil {
			t.Fatalf("%s cert: %v", tc.name, err)
		}
		cliKeyDER, _ := x509.MarshalPKCS8PrivateKey(cliKey)
		cliPair, err := tls.X509KeyPair(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cliDER}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: cliKeyDER}),
		)
		if err != nil {
			t.Fatalf("%s keypair: %v", tc.name, err)
		}
		c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", srv.Addr().String(), &tls.Config{
			Certificates:     []tls.Certificate{cliPair},
			RootCAs:          caPool,
			ServerName:       "s3.hanzo.svc.cluster.local",
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.MLKEM1024},
			NextProtos:       []string{ALPN},
		})
		if derr == nil {
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = c.Write([]byte("probe"))
			buf := make([]byte, 16)
			n, rerr := c.Read(buf)
			_ = c.Close()
			if rerr == nil && n > 0 {
				t.Fatalf("%s: expected rejection, but read %d bytes", tc.name, n)
			}
		}
	}
}

type testEd25519PKI struct {
	dir        string
	caFile     string
	serverCert string
	serverKey  string
	caPool     *x509.CertPool
	caCert     *x509.Certificate
	caKey      ed25519.PrivateKey
	serverTLS  tls.Certificate
	clientTLS  tls.Certificate
	// p256LeafSignedByEd25519CA is a NIST P-256 leaf signed by the trusted
	// Ed25519 CA — standard x509 verification would accept it, proving our
	// VerifyPeerCertificate hook explicitly bans P-256 even under opt-in modes.
	p256LeafSignedByEd25519CA tls.Certificate
}

func makeEd25519PKIWithP256Leaf(t *testing.T) testEd25519PKI {
	t.Helper()
	dir := t.TempDir()

	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "ed25519-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caPub, caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(Ed25519 CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(Ed25519 CA): %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, caPEM, 0o600)
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	signEdLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("ed25519.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", "s3.hanzo.svc.cluster.local"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, pub, caKey)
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

	sCertPEM, sKeyPEM, sPair := signEdLeaf(101, "ed25519-server", x509.ExtKeyUsageServerAuth)
	_, _, cPair := signEdLeaf(102, "ed25519-client", x509.ExtKeyUsageClientAuth)
	srvCert := filepath.Join(dir, "tls.crt")
	srvKey := filepath.Join(dir, "tls.key")
	_ = os.WriteFile(srvCert, sCertPEM, 0o600)
	_ = os.WriteFile(srvKey, sKeyPEM, 0o600)

	// Mint a P-256 leaf signed by the trusted Ed25519 CA.
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey(P256): %v", err)
	}
	p256LeafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(103),
		Subject:      pkix.Name{CommonName: "p256-leaf-signed-by-ed25519-ca"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost", "s3.hanzo.svc.cluster.local"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	p256LeafDER, err := x509.CreateCertificate(rand.Reader, p256LeafTmpl, caCert, p256Key.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(P256 leaf): %v", err)
	}
	p256KeyDER, _ := x509.MarshalPKCS8PrivateKey(p256Key)
	p256LeafPair, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p256LeafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p256KeyDER}),
	)
	if err != nil {
		t.Fatalf("X509KeyPair(P256 leaf): %v", err)
	}

	return testEd25519PKI{
		dir:                       dir,
		caFile:                    caFile,
		serverCert:                srvCert,
		serverKey:                 srvKey,
		caPool:                    caPool,
		caCert:                    caCert,
		caKey:                     caKey,
		serverTLS:                 sPair,
		clientTLS:                 cPair,
		p256LeafSignedByEd25519CA: p256LeafPair,
	}
}

func TestCryptoPolicy_DefaultStrictPurePQ_OptInHybridLegacy_P256AlwaysBanned(t *testing.T) {
	// 1. Default (unset env) -> Strict Pure-PQ.
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")
	p := ResolveCryptoPolicy()
	if !p.StrictPurePQ() || p.AllowHybrid || p.AllowLegacy {
		t.Fatalf("expected default Strict Pure-PQ, got %+v", p)
	}
	if !slices.Equal(p.CurvePreferences(), []tls.CurveID{tls.MLKEM1024}) {
		t.Fatalf("default CurvePreferences = %v, want [MLKEM1024]", p.CurvePreferences())
	}
	if err := p.ValidateCurve(tls.MLKEM1024); err != nil {
		t.Fatalf("ValidateCurve(MLKEM1024) = %v, want nil", err)
	}
	if err := p.ValidateCurve(tls.X25519MLKEM768); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("default ValidateCurve(X25519MLKEM768) = %v, want ErrPurePQRequired", err)
	}
	if err := p.ValidateCurve(tls.CurveP256); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("default ValidateCurve(CurveP256) = %v, want ErrP256Banned", err)
	}
	if err := p.ValidateCurve(tls.SecP256r1MLKEM768); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("default ValidateCurve(SecP256r1MLKEM768) = %v, want ErrP256Banned", err)
	}

	// 2. Opt-in Hybrid -> MLKEM1024 + X25519MLKEM768, NO classical curves, NO P-256.
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "true")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")
	p = ResolveCryptoPolicy()
	if p.StrictPurePQ() || !p.AllowHybrid || p.AllowLegacy {
		t.Fatalf("expected Hybrid opt-in policy, got %+v", p)
	}
	curves := p.CurvePreferences()
	if slices.Contains(curves, tls.CurveP256) || slices.Contains(curves, tls.SecP256r1MLKEM768) {
		t.Fatalf("hybrid CurvePreferences must NEVER include P-256: %v", curves)
	}
	if err := p.ValidateCurve(tls.X25519MLKEM768); err != nil {
		t.Fatalf("hybrid ValidateCurve(X25519MLKEM768) = %v, want nil", err)
	}
	if err := p.ValidateCurve(tls.X25519); err == nil {
		t.Fatal("hybrid ValidateCurve(X25519) = nil, want rejection")
	}
	if err := p.ValidateCurve(tls.CurveP256); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("hybrid ValidateCurve(CurveP256) = %v, want ErrP256Banned", err)
	}
	if err := p.ValidateCurve(tls.SecP256r1MLKEM768); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("hybrid ValidateCurve(SecP256r1MLKEM768) = %v, want ErrP256Banned", err)
	}

	// 3. Opt-in Legacy -> MLKEM1024 + X25519MLKEM768 + X25519 + P-384 + P-521, STILL NO P-256!
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "true")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "true")
	p = ResolveCryptoPolicy()
	if p.StrictPurePQ() || !p.AllowLegacy {
		t.Fatalf("expected Legacy opt-in policy, got %+v", p)
	}
	curves = p.CurvePreferences()
	if slices.Contains(curves, tls.CurveP256) || slices.Contains(curves, tls.SecP256r1MLKEM768) {
		t.Fatalf("legacy CurvePreferences must NEVER include P-256: %v", curves)
	}
	for _, allowed := range []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768, tls.X25519, tls.CurveP384, tls.CurveP521} {
		if err := p.ValidateCurve(allowed); err != nil {
			t.Fatalf("legacy ValidateCurve(%v) = %v, want nil", allowed, err)
		}
	}
	if err := p.ValidateCurve(tls.CurveP256); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("legacy ValidateCurve(CurveP256) = %v, want ErrP256Banned", err)
	}
	if err := p.ValidateCurve(tls.SecP256r1MLKEM768); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("legacy ValidateCurve(SecP256r1MLKEM768) = %v, want ErrP256Banned", err)
	}
}

func TestServer_OptInHybridCrypto_AcceptsX25519MLKEM768_StillBansP256(t *testing.T) {
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "true")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")

	edPKI := makeEd25519PKIWithP256Leaf(t)
	p256Cert, p256Key, p256CA, _, _ := makeP256Cert(t, "p256-banned-hybrid")
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hybrid-ok"))
	})

	// P-256 server cert MUST STILL be banned under HANZO_ALLOW_HYBRID_CRYPTO=true.
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: p256Cert,
		KeyFile:  p256Key,
		CAFile:   edPKI.caFile,
		Handler:  okHandler,
	}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("Listen(P-256 server cert under hybrid opt-in) = %v, want ErrP256Banned", err)
	}

	// P-256 CA cert MUST STILL be banned under HANZO_ALLOW_HYBRID_CRYPTO=true.
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: edPKI.serverCert,
		KeyFile:  edPKI.serverKey,
		CAFile:   p256CA,
		Handler:  okHandler,
	}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("Listen(P-256 CA cert under hybrid opt-in) = %v, want ErrP256Banned", err)
	}

	// Ed25519 PKI + X25519MLKEM768 succeeds when HANZO_ALLOW_HYBRID_CRYPTO=true.
	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: edPKI.serverCert,
		KeyFile:  edPKI.serverKey,
		CAFile:   edPKI.caFile,
		Handler:  okHandler,
	})
	if err != nil {
		t.Fatalf("Listen(hybrid opt-in Ed25519): %v", err)
	}
	defer func() { _ = srv.Close() }()
	addr := srv.Addr().String()

	// Hybrid X25519MLKEM768 client succeeds and completes a ZAP-HTTP request.
	rawConn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{
		Certificates:     []tls.Certificate{edPKI.clientTLS},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		NextProtos:       []string{ALPN},
	})
	if err != nil {
		t.Fatalf("hybrid X25519MLKEM768 dial failed: %v", err)
	}
	if st := rawConn.ConnectionState(); st.CurveID != tls.X25519MLKEM768 {
		_ = rawConn.Close()
		t.Fatalf("negotiated curve = %v, want X25519MLKEM768", st.CurveID)
	}
	zconn := transport.NewConn(rawConn, nil)
	t.Cleanup(func() { _ = zconn.Close() })
	status, _, body, _ := zapRequest(t, zconn, http.MethodGet, "s3.hanzo.ai", "/healthz", nil, nil)
	if status != http.StatusOK || string(body) != "hybrid-ok" {
		t.Fatalf("hybrid ZAP-HTTP request: status=%d body=%q", status, string(body))
	}

	assertRejected := func(name string, cfg *tls.Config) {
		t.Helper()
		c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, cfg)
		if derr != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Write([]byte("probe"))
		buf := make([]byte, 16)
		if n, rerr := c.Read(buf); rerr == nil && n > 0 {
			t.Fatalf("%s: expected rejection, but read %d bytes", name, n)
		}
	}

	// Classical X25519 curve MUST still be rejected in hybrid-only mode.
	assertRejected("hybrid-rejects-classical-X25519", &tls.Config{
		Certificates:     []tls.Certificate{edPKI.clientTLS},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
		NextProtos:       []string{ALPN},
	})

	// P-256 curve MUST be rejected under hybrid opt-in.
	assertRejected("hybrid-bans-CurveP256", &tls.Config{
		Certificates:     []tls.Certificate{edPKI.clientTLS},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
		NextProtos:       []string{ALPN},
	})

	// P-256 hybrid SecP256r1MLKEM768 MUST be rejected under hybrid opt-in.
	assertRejected("hybrid-bans-SecP256r1MLKEM768", &tls.Config{
		Certificates:     []tls.Certificate{edPKI.clientTLS},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.SecP256r1MLKEM768},
		NextProtos:       []string{ALPN},
	})

	// P-256 client leaf cert signed by the trusted Ed25519 CA MUST be rejected
	// by VerifyPeerCertificate under hybrid opt-in.
	assertRejected("hybrid-bans-P256-client-cert", &tls.Config{
		Certificates:     []tls.Certificate{edPKI.p256LeafSignedByEd25519CA},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		NextProtos:       []string{ALPN},
	})
}

func TestServer_OptInLegacyCrypto_AcceptsClassicalNonP256_StillBansP256(t *testing.T) {
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "true")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "true")

	edPKI := makeEd25519PKIWithP256Leaf(t)
	p256Cert, p256Key, p256CA, _, p256CAPool := makeP256Cert(t, "p256-banned-legacy")
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("legacy-ok"))
	})

	// P-256 server cert MUST STILL be banned under HANZO_ALLOW_LEGACY_CRYPTO=true.
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: p256Cert,
		KeyFile:  p256Key,
		CAFile:   edPKI.caFile,
		Handler:  okHandler,
	}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("Listen(P-256 server cert under legacy opt-in) = %v, want ErrP256Banned", err)
	}

	// P-256 CA cert MUST STILL be banned under HANZO_ALLOW_LEGACY_CRYPTO=true.
	if _, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: edPKI.serverCert,
		KeyFile:  edPKI.serverKey,
		CAFile:   p256CA,
		Handler:  okHandler,
	}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("Listen(P-256 CA cert under legacy opt-in) = %v, want ErrP256Banned", err)
	}

	srv, err := Listen(Config{
		Addr:     "127.0.0.1:0",
		CertFile: edPKI.serverCert,
		KeyFile:  edPKI.serverKey,
		CAFile:   edPKI.caFile,
		Handler:  okHandler,
	})
	if err != nil {
		t.Fatalf("Listen(legacy opt-in Ed25519): %v", err)
	}
	defer func() { _ = srv.Close() }()
	addr := srv.Addr().String()

	// Classical non-P-256 curves (X25519 and CurveP384) succeed under legacy opt-in.
	for _, curve := range []tls.CurveID{tls.X25519, tls.CurveP384} {
		rawConn, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{
			Certificates:     []tls.Certificate{edPKI.clientTLS},
			RootCAs:          edPKI.caPool,
			ServerName:       "s3.hanzo.svc.cluster.local",
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{curve},
			NextProtos:       []string{ALPN},
		})
		if derr != nil {
			t.Fatalf("legacy dial(%v) failed: %v", curve, derr)
		}
		if st := rawConn.ConnectionState(); st.CurveID != curve {
			_ = rawConn.Close()
			t.Fatalf("negotiated curve = %v, want %v", st.CurveID, curve)
		}
		zconn := transport.NewConn(rawConn, nil)
		status, _, body, _ := zapRequest(t, zconn, http.MethodGet, "s3.hanzo.ai", "/healthz", nil, nil)
		_ = zconn.Close()
		if status != http.StatusOK || string(body) != "legacy-ok" {
			t.Fatalf("legacy ZAP-HTTP request(%v): status=%d body=%q", curve, status, string(body))
		}
	}

	assertRejected := func(name, target string, cfg *tls.Config) {
		t.Helper()
		c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", target, cfg)
		if derr != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Write([]byte("probe"))
		buf := make([]byte, 16)
		if n, rerr := c.Read(buf); rerr == nil && n > 0 {
			t.Fatalf("%s: expected rejection, but read %d bytes", name, n)
		}
	}

	// CurveP256 MUST STILL be banned under HANZO_ALLOW_LEGACY_CRYPTO=true.
	assertRejected("legacy-bans-CurveP256", addr, &tls.Config{
		Certificates:     []tls.Certificate{edPKI.clientTLS},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
		NextProtos:       []string{ALPN},
	})

	// SecP256r1MLKEM768 MUST STILL be banned under HANZO_ALLOW_LEGACY_CRYPTO=true.
	assertRejected("legacy-bans-SecP256r1MLKEM768", addr, &tls.Config{
		Certificates:     []tls.Certificate{edPKI.clientTLS},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.SecP256r1MLKEM768},
		NextProtos:       []string{ALPN},
	})

	// P-256 leaf cert signed by the trusted Ed25519 CA MUST STILL be rejected
	// by VerifyPeerCertificate under HANZO_ALLOW_LEGACY_CRYPTO=true.
	assertRejected("legacy-bans-P256-client-leaf", addr, &tls.Config{
		Certificates:     []tls.Certificate{edPKI.p256LeafSignedByEd25519CA},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
		NextProtos:       []string{ALPN},
	})

	// Even if a caller injects a pre-built *tls.Config whose ClientCAs pool
	// contains a P-256 CA, VerifyPeerCertificate MUST reject a client chain
	// anchored at that P-256 CA (even if the leaf itself is Ed25519!).
	p256CAKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p256CATmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(200),
		Subject:               pkix.Name{CommonName: "injected-p256-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	p256CADER, _ := x509.CreateCertificate(rand.Reader, p256CATmpl, p256CATmpl, p256CAKey.Public(), p256CAKey)
	p256CACert, _ := x509.ParseCertificate(p256CADER)
	injectedPool := x509.NewCertPool()
	injectedPool.AddCert(p256CACert)
	_ = p256CAPool

	edLeafPub, edLeafPriv, _ := ed25519.GenerateKey(rand.Reader)
	edLeafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(201),
		Subject:      pkix.Name{CommonName: "ed25519-leaf-under-p256-ca"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	edLeafDER, _ := x509.CreateCertificate(rand.Reader, edLeafTmpl, p256CACert, edLeafPub, p256CAKey)
	edLeafKeyDER, _ := x509.MarshalPKCS8PrivateKey(edLeafPriv)
	edLeafUnderP256CA, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: edLeafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: edLeafKeyDER}),
	)
	if err != nil {
		t.Fatalf("X509KeyPair(edLeafUnderP256CA): %v", err)
	}

	srvInjected, err := Listen(Config{
		Addr: "127.0.0.1:0",
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{edPKI.serverTLS},
			ClientCAs:    injectedPool,
		},
		Handler: okHandler,
	})
	if err != nil {
		t.Fatalf("Listen(injected ClientCAs): %v", err)
	}
	defer func() { _ = srvInjected.Close() }()

	assertRejected("legacy-bans-P256-root-CA-in-verified-chain", srvInjected.Addr().String(), &tls.Config{
		Certificates:     []tls.Certificate{edLeafUnderP256CA},
		RootCAs:          edPKI.caPool,
		ServerName:       "s3.hanzo.svc.cluster.local",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
		NextProtos:       []string{ALPN},
	})
}

func TestHardenHTTPSTLS_DefaultStrictAndUnconditionalP256Ban(t *testing.T) {
	edPKI := makeEd25519PKIWithP256Leaf(t)
	_, _, _, p256Pair, _ := makeP256Cert(t, "p256-https")

	// 1. Default Strict Pure-PQ rejects Ed25519 and P-256 server certs and pins MLKEM1024.
	strictCfg := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &edPKI.serverTLS, nil
		},
	}
	if err := HardenHTTPSTLS(strictCfg, CryptoPolicy{}); err != nil {
		t.Fatalf("HardenHTTPSTLS(strict): %v", err)
	}
	if !slices.Equal(strictCfg.CurvePreferences, []tls.CurveID{tls.MLKEM1024}) {
		t.Fatalf("strict HTTPS CurvePreferences = %v, want [MLKEM1024]", strictCfg.CurvePreferences)
	}
	if _, err := strictCfg.GetCertificate(&tls.ClientHelloInfo{}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("strict HTTPS GetCertificate(Ed25519) = %v, want ErrPurePQRequired", err)
	}

	// 2. Under Legacy opt-in, Ed25519 is accepted, CurveP256 is NEVER in CurvePreferences,
	//    and P-256 certs are STILL rejected in GetCertificate and VerifyPeerCertificate.
	legacyPolicy := CryptoPolicy{AllowHybrid: true, AllowLegacy: true}
	legacyCfg := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &p256Pair, nil
		},
	}
	if err := HardenHTTPSTLS(legacyCfg, legacyPolicy); err != nil {
		t.Fatalf("HardenHTTPSTLS(legacy): %v", err)
	}
	if slices.Contains(legacyCfg.CurvePreferences, tls.CurveP256) || slices.Contains(legacyCfg.CurvePreferences, tls.SecP256r1MLKEM768) {
		t.Fatalf("legacy HTTPS CurvePreferences must NEVER include P-256: %v", legacyCfg.CurvePreferences)
	}
	if _, err := legacyCfg.GetCertificate(&tls.ClientHelloInfo{}); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("legacy HTTPS GetCertificate(P-256) = %v, want ErrP256Banned", err)
	}
	if err := legacyCfg.VerifyPeerCertificate(edPKI.p256LeafSignedByEd25519CA.Certificate, nil); !errors.Is(err, ErrP256Banned) {
		t.Fatalf("legacy HTTPS VerifyPeerCertificate(P-256 leaf) = %v, want ErrP256Banned", err)
	}
}

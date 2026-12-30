// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package s3api_test

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/valyala/fasthttp"
	"zap-proto.io/go/transport"
	zaphttp "zap-proto.io/http"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/s3api"
	filersvc "hanzo.ai/s3/s3/svc/filer"
	"hanzo.ai/s3/s3/svc/object"
	"hanzo.ai/s3/s3/util"
	util_http "hanzo.ai/s3/s3/util/http"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
	"hanzo.ai/s3/s3/zaphttpserver"
)

type pqTestFiles struct {
	caFile      string
	srvCertFile string
	srvKeyFile  string
	cliCertFile string
	cliKeyFile  string
	srvCert     tls.Certificate
	cliCert     tls.Certificate
	caPool      *x509.CertPool
}

func mintPQTestFiles(t *testing.T) pqTestFiles {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-s3-e2e-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	mint := func(serial int64, cn, certName, keyName string, ekus ...x509.ExtKeyUsage) (string, string, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa leaf %s: %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ekus,
			DNSNames:     []string{"localhost", cn, "s3.hanzo.svc", "hanzo-pq-zap.internal"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf %s: %v", cn, err)
		}
		kDER, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatalf("marshal key %s: %v", cn, err)
		}
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		kPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kDER})
		cFile := filepath.Join(dir, certName)
		kFile := filepath.Join(dir, keyName)
		_ = os.WriteFile(cFile, cPEM, 0o600)
		_ = os.WriteFile(kFile, kPEM, 0o600)
		pair, err := tls.X509KeyPair(cPEM, kPEM)
		if err != nil {
			t.Fatalf("X509KeyPair(%s): %v", cn, err)
		}
		return cFile, kFile, pair
	}

	sCertFile, sKeyFile, sPair := mint(2, "s3.hanzo.svc", "tls.crt", "tls.key", x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	cCertFile, cKeyFile, cPair := mint(3, "ingress.hanzo.svc", "client.crt", "client.key", x509.ExtKeyUsageClientAuth)
	return pqTestFiles{
		caFile:      caFile,
		srvCertFile: sCertFile,
		srvKeyFile:  sKeyFile,
		cliCertFile: cCertFile,
		cliKeyFile:  cKeyFile,
		srvCert:     sPair,
		cliCert:     cPair,
		caPool:      pool,
	}
}

func dialS3ZapHTTP(t *testing.T, addr string, cliTLS *tls.Config) transport.Conn {
	t.Helper()
	conn, err := transport.DialPurePQ("tcp", addr, cliTLS)
	if err != nil {
		t.Fatalf("DialPurePQ(%s): %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := conn.TLS()
	if err := transport.VerifyPurePQTLSState(st); err != nil {
		t.Fatalf("VerifyPurePQTLSState: %v", err)
	}
	if st.CurveID != tls.MLKEM1024 {
		t.Fatalf("negotiated curve = %v, want MLKEM1024", st.CurveID)
	}
	if st.NegotiatedProtocol != zaphttpserver.ALPN {
		t.Fatalf("negotiated ALPN = %q, want %q", st.NegotiatedProtocol, zaphttpserver.ALPN)
	}
	return conn
}

func recvS3ZapHTTP(t *testing.T, st transport.Stream) (int, http.Header, []byte, bool) {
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
				t.Fatalf("Recv chunk: %v", rerr)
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

func doS3ZapHTTP(t *testing.T, conn transport.Conn, method, uri string, headers map[string]string, body []byte) (int, http.Header, []byte, bool) {
	t.Helper()
	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)
	freq.Header.SetMethod(method)
	freq.SetRequestURI(uri)
	freq.Header.SetHost("s3.hanzo.svc")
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
	st, err := conn.OpenStream(zaphttpserver.MethodHTTP, reqFrame)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer func() { _ = st.CloseSend() }()
	return recvS3ZapHTTP(t, st)
}

func doS3ZapHTTPStreamPut(t *testing.T, conn transport.Conn, uri string, payload []byte, chunkSize int) (int, http.Header, []byte, bool) {
	t.Helper()
	freq := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(freq)
	freq.Header.SetMethod(http.MethodPut)
	freq.SetRequestURI(uri)
	freq.Header.SetHost("s3.hanzo.svc")
	freq.Header.Set(zaphttpserver.HeaderStreamContentLength, strconv.Itoa(len(payload)))
	reqFrame, err := zaphttp.MarshalRequest(freq)
	if err != nil {
		t.Fatalf("MarshalRequest: %v", err)
	}
	st, err := conn.OpenStream(zaphttpserver.MethodHTTPStream, reqFrame)
	if err != nil {
		t.Fatalf("OpenStream(MethodHTTPStream): %v", err)
	}
	for off := 0; off < len(payload); off += chunkSize {
		end := off + chunkSize
		if end > len(payload) {
			end = len(payload)
		}
		if err := st.Send(payload[off:end]); err != nil {
			t.Fatalf("st.Send: %v", err)
		}
	}
	if err := st.CloseSend(); err != nil {
		t.Fatalf("CloseSend: %v", err)
	}
	return recvS3ZapHTTP(t, st)
}

// TestS3ApiServer_PurePQ_ZAPHTTP_EndToEnd verifies the real s3api.S3ApiServer
// mux.Router served over Pure-PQ mTLS 1.3 ZAP-HTTP (ALPN "zap-stream/1"):
//   - /healthz and /readyz probes
//   - CreateBucket + >128 KiB unary PUT + >128 KiB streaming PUT
//   - >128 KiB streaming GET (FrameResponseHead + <=64 KiB chunks) + Range GET
//   - Cross-protocol read parity with native binary Pure-PQ ZAP (:18901)
//   - Classical TLS, missing client cert, and plaintext HTTP rejected closed
func TestS3ApiServer_PurePQ_ZAPHTTP_EndToEnd(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	if util_http.GetGlobalHttpClient() == nil {
		util_http.InitGlobalHttpClient()
	}

	pki := mintPQTestFiles(t)

	// Wire Pure-PQ certs for the internal filer ZAP listener + client.
	// Hold v.Lock() around v.Set because util.ViperProxy guards GetString with
	// v.Mutex while embedded viper.Viper.Set does not acquire it.
	v := util.GetViper()
	prevVals := map[string]string{
		"grpc.ca":          v.GetString("grpc.ca"),
		"grpc.filer.cert":  v.GetString("grpc.filer.cert"),
		"grpc.filer.key":   v.GetString("grpc.filer.key"),
		"grpc.server_name": v.GetString("grpc.server_name"),
	}
	setViper := func(vals map[string]string) {
		v.Lock()
		defer v.Unlock()
		for k, val := range vals {
			v.Set(k, val)
		}
	}
	t.Cleanup(func() { setViper(prevVals) })
	setViper(map[string]string{
		"grpc.ca":          pki.caFile,
		"grpc.filer.cert":  pki.srvCertFile,
		"grpc.filer.key":   pki.srvKeyFile,
		"grpc.server_name": "s3.hanzo.svc",
	})

	vol := newMemVolumeServer(t)
	filerImpl := newMemFilerServer(vol)
	filerSrv, _, err := pb.ListenStreamZap("127.0.0.1:0", "grpc.filer",
		filerwire.Dispatch(filersvc.NewServerBackend(filerImpl)),
		filerstream.Handler(filersvc.NewStreamServer(filerImpl)))
	if err != nil {
		t.Fatalf("ListenStreamZap filer: %v", err)
	}
	t.Cleanup(func() { _ = filerSrv.Close() })
	filerPort := filerSrv.Addr().(*net.TCPAddr).Port
	filerAddr := pb.ServerAddress(fmt.Sprintf("127.0.0.1:8888.%d", filerPort))

	filerDialTLS, err := pb.MustPQClientTLSConfig(v, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig(grpc.filer): %v", err)
	}

	router := mux.NewRouter().SkipClean(true)
	s3a, err := s3api.NewS3ApiServerWithStore(router, &s3api.S3ApiServerOption{
		Filers:         []pb.ServerAddress{filerAddr},
		BucketsPath:    "/buckets",
		GrpcDialOption: pb.DialOption{TLS: filerDialTLS},
		AllowedOrigins: []string{"*"},
	}, "memory")
	if err != nil {
		t.Fatalf("NewS3ApiServerWithStore: %v", err)
	}
	t.Cleanup(s3a.Shutdown)

	// Start Pure-PQ ZAP-HTTP listener wrapping the exact S3 API router.
	zapHTTP, err := zaphttpserver.Listen(zaphttpserver.Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.srvCertFile,
		KeyFile:  pki.srvKeyFile,
		CAFile:   pki.caFile,
		Handler:  router,
	})
	if err != nil {
		t.Fatalf("zaphttpserver.Listen: %v", err)
	}
	t.Cleanup(func() { _ = zapHTTP.Close() })

	// Also start native binary Pure-PQ ZAP object server (:18901 equivalent)
	// sharing the same filerClient & readerCache for cross-protocol parity check.
	zapStore := object.NewFilerStoreWithOptions(object.FilerStoreOptions{
		Filers:      []pb.ServerAddress{filerAddr},
		DialOption:  pb.DialOption{TLS: filerDialTLS},
		BucketsPath: "/buckets",
		FilerClient: s3a.FilerClient(),
		ReaderCache: s3a.ReaderCache(),
		MinPartSize: 5 * 1024 * 1024,
	})
	zapObjSrv, err := object.ServePurePQ("tcp", "127.0.0.1:0", zapStore, &tls.Config{
		Certificates: []tls.Certificate{pki.srvCert},
		ClientCAs:    pki.caPool,
	}, object.WithAuthorizer(s3apiZAPAuth{s3a: s3a}))
	if err != nil {
		t.Fatalf("object.ServePurePQ: %v", err)
	}
	t.Cleanup(func() { _ = zapObjSrv.Close() })

	cliTLS := transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.cliCert},
		RootCAs:      pki.caPool,
		ServerName:   "s3.hanzo.svc",
		NextProtos:   []string{zaphttpserver.ALPN},
	})
	conn := dialS3ZapHTTP(t, zapHTTP.Addr().String(), cliTLS)

	// Dial native binary Pure-PQ ZAP object client (:18901 equivalent).
	zapObjCli, err := object.DialPurePQ("tcp", zapObjSrv.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{pki.cliCert},
		RootCAs:      pki.caPool,
		ServerName:   "s3.hanzo.svc",
	})
	if err != nil {
		t.Fatalf("object.DialPurePQ: %v", err)
	}
	t.Cleanup(func() { _ = zapObjCli.Close() })

	// 1. Health probes (/healthz, /readyz) over Pure-PQ ZAP-HTTP.
	for _, p := range []string{"/healthz", "/readyz"} {
		st, _, _, _ := doS3ZapHTTP(t, conn, http.MethodGet, p, nil, nil)
		if st != http.StatusOK {
			t.Fatalf("GET %s: status=%d, want 200", p, st)
		}
	}

	// 2. Create bucket via native ZAP (memFilerServer stub) and verify HEAD bucket over ZAP-HTTP.
	if err := zapObjCli.MakeBucket("pq-zap-http-bucket", "us-east-1"); err != nil {
		t.Fatalf("MakeBucket: %v", err)
	}
	st, _, _, _ := doS3ZapHTTP(t, conn, http.MethodHead, "/pq-zap-http-bucket", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("HEAD /pq-zap-http-bucket: status=%d, want 200", st)
	}

	// 3. Large (>128 KiB) unary PUT -> streamed GET (>64 KiB FrameResponseHead + chunks).
	payloadA := makePatternBytes(256<<10+777, 1) // ~256.7 KiB
	st, _, body, _ := doS3ZapHTTP(t, conn, http.MethodPut, "/pq-zap-http-bucket/unary-256k.bin", map[string]string{
		"Content-Type": "application/octet-stream",
	}, payloadA)
	if st != http.StatusOK {
		t.Fatalf("PUT unary-256k: status=%d body=%s", st, body)
	}

	st, _, gotA, streamed := doS3ZapHTTP(t, conn, http.MethodGet, "/pq-zap-http-bucket/unary-256k.bin", nil, nil)
	if st != http.StatusOK || !streamed || !bytes.Equal(gotA, payloadA) {
		t.Fatalf("GET unary-256k: status=%d streamed=%v len=%d want=%d", st, streamed, len(gotA), len(payloadA))
	}

	// 4. Large (>128 KiB) chunked streaming PUT (32 KiB frames) -> streamed GET + Range GET.
	payloadB := makePatternBytes(300<<10+123, 2) // ~300.1 KiB
	st, _, body, _ = doS3ZapHTTPStreamPut(t, conn, "/pq-zap-http-bucket/stream-300k.bin", payloadB, 32<<10)
	if st != http.StatusOK {
		t.Fatalf("PUT stream-300k: status=%d body=%s", st, body)
	}

	st, _, gotB, streamed := doS3ZapHTTP(t, conn, http.MethodGet, "/pq-zap-http-bucket/stream-300k.bin", nil, nil)
	if st != http.StatusOK || !streamed || !bytes.Equal(gotB, payloadB) {
		t.Fatalf("GET stream-300k: status=%d streamed=%v len=%d want=%d", st, streamed, len(gotB), len(payloadB))
	}

	st, _, partial, _ := doS3ZapHTTP(t, conn, http.MethodGet, "/pq-zap-http-bucket/stream-300k.bin", map[string]string{
		"Range": "bytes=1000-70000",
	}, nil)
	if st != http.StatusPartialContent || !bytes.Equal(partial, payloadB[1000:70001]) {
		t.Fatalf("Range GET: status=%d len=%d want=%d", st, len(partial), 69001)
	}

	// 5. Cross-protocol parity: read stream-300k.bin via native binary Pure-PQ ZAP (:18901).
	objRes, err := zapObjCli.GetObjectWithOptions("pq-zap-http-bucket", "stream-300k.bin", object.GetOptions{})
	if err != nil {
		t.Fatalf("native ZAP GetObject: %v", err)
	}
	if !bytes.Equal(objRes.Data, payloadB) {
		t.Fatalf("native ZAP GetObject mismatch: got %d bytes, want %d", len(objRes.Data), len(payloadB))
	}

	// 6. Reject classical curve, missing client cert, and plaintext HTTP.
	addr := zapHTTP.Addr().String()
	for _, tc := range []struct {
		name string
		cfg  *tls.Config
	}{
		{
			name: "classical-P256",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{pki.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3.hanzo.svc",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.CurveP256},
				NextProtos:       []string{zaphttpserver.ALPN},
			},
		},
		{
			name: "missing-client-cert",
			cfg: &tls.Config{
				RootCAs:          pki.caPool,
				ServerName:       "s3.hanzo.svc",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.MLKEM1024},
				NextProtos:       []string{zaphttpserver.ALPN},
			},
		},
	} {
		c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, tc.cfg)
		if derr == nil {
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = c.Write([]byte("probe"))
			buf := make([]byte, 16)
			n, rerr := c.Read(buf)
			_ = c.Close()
			if rerr == nil && n > 0 {
				t.Fatalf("%s: expected rejection, read %d bytes", tc.name, n)
			}
		}
	}

	raw, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("tcp dial: %v", err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = raw.Write([]byte("GET /healthz HTTP/1.1\r\nHost: s3.hanzo.svc\r\n\r\n"))
	rawResp, _ := io.ReadAll(raw)
	if bytes.Contains(rawResp, []byte("HTTP/1.1")) {
		t.Fatalf("plaintext HTTP succeeded against ZAP-HTTP port: %q", string(rawResp))
	}
}

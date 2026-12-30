// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package s3api_test

import (
	"bufio"
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/mux"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/s3api"
	filersvc "hanzo.ai/s3/s3/svc/filer"
	"hanzo.ai/s3/s3/svc/object"
	"hanzo.ai/s3/s3/util"
	util_http "hanzo.ai/s3/s3/util/http"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
	"hanzo.ai/s3/s3/zapserver"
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

type nativeZapClient struct {
	conn *tls.Conn
	br   *bufio.Reader
	rbuf []byte
	wbuf []byte
}

func dialS3NativeZap(t *testing.T, addr string, cliTLS *tls.Config) *nativeZapClient {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, cliTLS)
	if err != nil {
		t.Fatalf("tls.Dial(%s): %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	st := conn.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&st); err != nil {
		t.Fatalf("VerifyPurePQTLSState: %v", err)
	}
	if st.CurveID != tls.MLKEM1024 {
		t.Fatalf("negotiated curve = %v, want MLKEM1024", st.CurveID)
	}
	if st.NegotiatedProtocol != "" {
		t.Fatalf("expected zero ALPN (native binary PQ ZAP), got %q", st.NegotiatedProtocol)
	}
	return &nativeZapClient{
		conn: conn,
		br:   bufio.NewReaderSize(conn, 16<<10),
	}
}

func (c *nativeZapClient) do(t *testing.T, method, uri string, headers map[string]string, body []byte) (int, http.Header, []byte, bool) {
	t.Helper()
	_ = c.conn.SetDeadline(time.Now().Add(15 * time.Second))
	pairs := make([]zapserver.HeaderPair, 0, len(headers)+1)
	pairs = append(pairs, zapserver.HeaderPair{Key: "Host", Value: "s3.hanzo.svc"})
	for k, v := range headers {
		pairs = append(pairs, zapserver.HeaderPair{Key: k, Value: v})
	}
	reqBytes := zapserver.BuildOpRequestBytes(zapserver.OpRequest{
		OpID:    method + " " + uri,
		Headers: pairs,
		Payload: body,
	})
	var err error
	c.wbuf, err = zapserver.WriteFrame(c.conn, c.wbuf, reqBytes)
	if err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	c.rbuf, err = zapserver.ReadFrameInto(c.br, c.rbuf, zapserver.DefaultMaxFrameSize)
	if err != nil {
		t.Fatalf("ReadFrameInto(OpResponse): %v", err)
	}
	msg, err := zaplib.Parse(c.rbuf)
	if err != nil {
		t.Fatalf("zap.Parse(OpResponse): %v", err)
	}
	opResp, err := zapserver.ReadOpResponse(msg)
	if err != nil {
		t.Fatalf("ReadOpResponse: %v", err)
	}
	hdr := make(http.Header, len(opResp.Headers))
	for _, kv := range opResp.Headers {
		hdr.Add(textproto.CanonicalMIMEHeaderKey(kv.Key), kv.Value)
	}
	if opResp.EdgeFlags&zapserver.EdgeFlagStreaming == 0 {
		return int(opResp.Status), hdr, append([]byte(nil), opResp.Payload...), false
	}

	var out bytes.Buffer
	out.Write(opResp.Payload)
	for {
		c.rbuf, err = zapserver.ReadFrameInto(c.br, c.rbuf, zapserver.DefaultMaxFrameSize)
		if err != nil {
			t.Fatalf("ReadFrameInto(StreamFrame): %v", err)
		}
		fmsg, err := zaplib.Parse(c.rbuf)
		if err != nil {
			t.Fatalf("zap.Parse(StreamFrame): %v", err)
		}
		frame := zapserver.ReadStreamFrame(fmsg)
		if len(frame.Data) > 0 {
			out.Write(frame.Data)
		}
		if frame.Flags&zapserver.StreamFlagEnd != 0 {
			break
		}
	}
	return int(opResp.Status), hdr, out.Bytes(), true
}

// TestS3ApiServer_PurePQ_NativeZAP_EndToEnd verifies the real s3api.S3ApiServer
// mux.Router served over 100% Pure Native Zero-Copy Binary PQ ZAP (:18902):
//   - /healthz and /readyz probes (MsgTypeOpRequest 0x82 -> MsgTypeOpResponse 0x83, Status=200)
//   - CreateBucket + HEAD bucket + >256 KiB PUT
//   - >256 KiB streamed GET (EdgeFlagStreaming + MsgTypeStreamFrame 0x84 chunks) + Range GET
//   - Cross-protocol read parity with native binary Pure-PQ ZAP object service (:18901)
//   - Classical/P-256 curve, missing client cert, and plaintext HTTP rejected fail-closed
func TestS3ApiServer_PurePQ_NativeZAP_EndToEnd(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")
	if util_http.GetGlobalHttpClient() == nil {
		util_http.InitGlobalHttpClient()
	}

	pki := mintPQTestFiles(t)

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

	// Start Pure-PQ native binary ZAP listener (:18902 equivalent) wrapping S3 API router.
	zapEdge, err := zapserver.Listen(zapserver.Config{
		Addr:     "127.0.0.1:0",
		CertFile: pki.srvCertFile,
		KeyFile:  pki.srvKeyFile,
		CAFile:   pki.caFile,
		Handler:  router,
	})
	if err != nil {
		t.Fatalf("zapserver.Listen: %v", err)
	}
	t.Cleanup(func() { _ = zapEdge.Close() })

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
	})
	cli := dialS3NativeZap(t, zapEdge.Addr().String(), cliTLS)

	zapObjCli, err := object.DialPurePQ("tcp", zapObjSrv.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{pki.cliCert},
		RootCAs:      pki.caPool,
		ServerName:   "s3.hanzo.svc",
	})
	if err != nil {
		t.Fatalf("object.DialPurePQ: %v", err)
	}
	t.Cleanup(func() { _ = zapObjCli.Close() })

	// 1. Health probes (/healthz, /readyz) over native binary Pure-PQ ZAP.
	for _, p := range []string{"/healthz", "/readyz"} {
		st, _, _, _ := cli.do(t, http.MethodGet, p, nil, nil)
		if st != http.StatusOK {
			t.Fatalf("GET %s: status=%d, want 200", p, st)
		}
	}

	// 2. Create bucket via native ZAP object service (:18901) and HEAD bucket over native ZAP API (:18902).
	if err := zapObjCli.MakeBucket("pq-native-zap-bucket", "us-east-1"); err != nil {
		t.Fatalf("MakeBucket: %v", err)
	}
	st, _, _, _ := cli.do(t, http.MethodHead, "/pq-native-zap-bucket", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("HEAD /pq-native-zap-bucket: status=%d, want 200", st)
	}

	// 3. Large (>256 KiB) PUT -> streamed GET (>64 KiB EdgeFlagStreaming + StreamFrames) + Range GET.
	payloadA := makePatternBytes(256<<10+777, 1)
	st, _, body, _ := cli.do(t, http.MethodPut, "/pq-native-zap-bucket/obj-256k.bin", map[string]string{
		"Content-Type": "application/octet-stream",
	}, payloadA)
	if st != http.StatusOK {
		t.Fatalf("PUT obj-256k: status=%d body=%s", st, body)
	}

	st, _, gotA, streamed := cli.do(t, http.MethodGet, "/pq-native-zap-bucket/obj-256k.bin", nil, nil)
	if st != http.StatusOK || !streamed || !bytes.Equal(gotA, payloadA) {
		t.Fatalf("GET obj-256k: status=%d streamed=%v len=%d want=%d", st, streamed, len(gotA), len(payloadA))
	}

	st, _, partial, _ := cli.do(t, http.MethodGet, "/pq-native-zap-bucket/obj-256k.bin", map[string]string{
		"Range": "bytes=1000-70000",
	}, nil)
	if st != http.StatusPartialContent || !bytes.Equal(partial, payloadA[1000:70001]) {
		t.Fatalf("Range GET: status=%d len=%d want=%d", st, len(partial), 69001)
	}

	// 4. Cross-protocol parity: read obj-256k.bin via native binary Pure-PQ ZAP object service (:18901).
	objRes, err := zapObjCli.GetObjectWithOptions("pq-native-zap-bucket", "obj-256k.bin", object.GetOptions{})
	if err != nil {
		t.Fatalf("native ZAP GetObject: %v", err)
	}
	if !bytes.Equal(objRes.Data, payloadA) {
		t.Fatalf("native ZAP GetObject mismatch: got %d bytes, want %d", len(objRes.Data), len(payloadA))
	}

	// 5. Reject classical P-256 curve, missing client cert, and plaintext HTTP.
	addr := zapEdge.Addr().String()
	for _, tc := range []struct {
		name string
		cfg  *tls.Config
	}{
		{
			name: "banned-P256",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{pki.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3.hanzo.svc",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.CurveP256},
			},
		},
		{
			name: "classical-X25519",
			cfg: &tls.Config{
				Certificates:     []tls.Certificate{pki.cliCert},
				RootCAs:          pki.caPool,
				ServerName:       "s3.hanzo.svc",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.X25519},
			},
		},
		{
			name: "missing-client-cert",
			cfg: &tls.Config{
				RootCAs:          pki.caPool,
				ServerName:       "s3.hanzo.svc",
				MinVersion:       tls.VersionTLS13,
				CurvePreferences: []tls.CurveID{tls.MLKEM1024},
			},
		},
	} {
		c, derr := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, tc.cfg)
		if derr == nil {
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = zapserver.WriteFrame(c, nil, zapserver.BuildOpRequestBytes(zapserver.OpRequest{OpID: "GET /healthz"}))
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
		t.Fatalf("plaintext HTTP succeeded against native ZAP port: %q", string(rawResp))
	}
}

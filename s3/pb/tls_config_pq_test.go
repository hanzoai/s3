package pb

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/util"
)

type testPKI struct {
	caPath   string
	certPath string
	keyPath  string
	cert     tls.Certificate
	caPool   *x509.CertPool
}

func generateTestPKI(t *testing.T, cn string) testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost", cn},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caTmpl, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	certPath := filepath.Join(dir, "leaf.crt")
	keyPath := filepath.Join(dir, "leaf.key")
	if err := os.WriteFile(certPath, leafPEM, 0600); err != nil {
		t.Fatalf("write leaf.crt: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		t.Fatalf("write leaf.key: %v", err)
	}

	tlsCert, err := tls.X509KeyPair(leafPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	return testPKI{
		caPath:   caPath,
		certPath: certPath,
		keyPath:  keyPath,
		cert:     tlsCert,
		caPool:   pool,
	}
}

func TestRequirePQ_EnvAndViper(t *testing.T) {
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "")
	util.GetViper().Set("zap.require_pq", false)
	t.Cleanup(func() { util.GetViper().Set("zap.require_pq", false) })

	if RequirePQ() {
		t.Fatal("expected RequirePQ() == false by default")
	}

	for _, val := range []string{"1", "true", "TRUE", "yes", "Yes"} {
		t.Setenv("HANZO_ZAP_REQUIRE_PQ", val)
		if !RequirePQ() {
			t.Fatalf("expected RequirePQ() == true for HANZO_ZAP_REQUIRE_PQ=%q", val)
		}
	}

	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "0")
	if RequirePQ() {
		t.Fatal("expected RequirePQ() == false for HANZO_ZAP_REQUIRE_PQ=0")
	}

	util.GetViper().Set("zap.require_pq", true)
	if !RequirePQ() {
		t.Fatal("expected RequirePQ() == true when viper zap.require_pq=true")
	}
}

func TestMustPQTLSConfig_FailClosedWhenCertsMissing(t *testing.T) {
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "1")
	v := viper.New()
	vp := &util.ViperProxy{Viper: v}

	if cfg, err := MustPQServerTLSConfig(vp, "grpc.master"); !errors.Is(err, transport.ErrPQRequired) || cfg != nil {
		t.Fatalf("MustPQServerTLSConfig missing certs = (%v, %v), want ErrPQRequired", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(vp, "grpc.master"); !errors.Is(err, transport.ErrPQRequired) || cfg != nil {
		t.Fatalf("MustPQClientTLSConfig missing certs = (%v, %v), want ErrPQRequired", cfg, err)
	}
	if cfg, err := MustPQServerTLSConfig(nil, "grpc.master"); !errors.Is(err, transport.ErrPQRequired) || cfg != nil {
		t.Fatalf("MustPQServerTLSConfig nil viper = (%v, %v), want ErrPQRequired", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(nil, "grpc.master"); !errors.Is(err, transport.ErrPQRequired) || cfg != nil {
		t.Fatalf("MustPQClientTLSConfig nil viper = (%v, %v), want ErrPQRequired", cfg, err)
	}

	// DialZap and ListenStreamZap must fail closed with ErrPQRequired instead of plaintext fallback.
	if conn, err := DialZap("127.0.0.1:1", "grpc.filer"); !errors.Is(err, transport.ErrPQRequired) || conn != nil {
		t.Fatalf("DialZap without certs under RequirePQ = (%v, %v), want ErrPQRequired", conn, err)
	}
	if srv, pq, err := ListenStreamZap("127.0.0.1:0", "grpc.filer", func(b []byte) ([]byte, error) { return b, nil }, nil); !errors.Is(err, transport.ErrPQRequired) || srv != nil || pq {
		t.Fatalf("ListenStreamZap without certs under RequirePQ = (%v, %v, %v), want ErrPQRequired", srv, pq, err)
	}

	// Plaintext conn rejected by NewVerifiedZapFilerClient under RequirePQ.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	plainConn := transport.NewConn(c1, nil)
	defer plainConn.Close()
	if _, err := NewVerifiedZapFilerClient(plainConn); !errors.Is(err, transport.ErrPQRequired) {
		t.Fatalf("NewVerifiedZapFilerClient(plaintext) under RequirePQ = %v, want ErrPQRequired", err)
	}
}

func TestPQZapRoundtrip_X25519MLKEM768_AndRejectsClassicalX25519(t *testing.T) {
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "1")
	pki := generateTestPKI(t, "filer.hanzo.test")

	v := viper.New()
	v.Set("zap.require_pq", true)
	v.Set("grpc.ca", pki.caPath)
	v.Set("grpc.filer.cert", pki.certPath)
	v.Set("grpc.filer.key", pki.keyPath)
	v.Set("grpc.filer.allowed_commonNames", "filer.hanzo.test")
	vp := &util.ViperProxy{Viper: v}

	srvCfg, err := MustPQServerTLSConfig(vp, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig: %v", err)
	}
	if srvCfg.MinVersion != tls.VersionTLS13 || len(srvCfg.CurvePreferences) != 1 || srvCfg.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("server TLS config not PQ-pinned: min=%x curves=%v", srvCfg.MinVersion, srvCfg.CurvePreferences)
	}

	cliCfg, err := MustPQClientTLSConfig(vp, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig: %v", err)
	}
	cliCfg.ServerName = "filer.hanzo.test"
	if cliCfg.MinVersion != tls.VersionTLS13 || len(cliCfg.CurvePreferences) != 1 || cliCfg.CurvePreferences[0] != tls.X25519MLKEM768 {
		t.Fatalf("client TLS config not PQ-pinned: min=%x curves=%v", cliCfg.MinVersion, cliCfg.CurvePreferences)
	}

	wantPayload := []byte("pq-zap-x25519mlkem768-ok")
	dispatch := func(env []byte) ([]byte, error) {
		c, err := rpc.ParseRequest(env)
		if err != nil {
			return nil, err
		}
		return rpc.BuildResponse(rpc.StatusOK, c.PromiseID, wantPayload), nil
	}

	srv, err := transport.ListenStreamTLS("tcp", "127.0.0.1:0", srvCfg, dispatch, nil)
	if err != nil {
		t.Fatalf("ListenStreamTLS: %v", err)
	}
	defer srv.Close()

	// 1. Positive path: PQ client <-> PQ server succeeds with X25519MLKEM768.
	conn, err := transport.DialTLS("tcp", srv.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("DialTLS PQ: %v", err)
	}
	defer conn.Close()

	if err := transport.VerifyPQTLSState(conn.TLS()); err != nil {
		t.Fatalf("VerifyPQTLSState failed on PQ connection: %v", err)
	}
	if err := VerifyZapConnPQ(conn); err != nil {
		t.Fatalf("VerifyZapConnPQ failed on PQ connection: %v", err)
	}
	if _, err := NewVerifiedZapFilerClient(conn); err != nil {
		t.Fatalf("NewVerifiedZapFilerClient failed on PQ connection: %v", err)
	}
	callEnv := rpc.BuildRequest(rpc.Call{
		Method:    1,
		PromiseID: conn.NextPromiseID(),
		Payload:   []byte("ping"),
	})
	resp, err := conn.Call(callEnv)
	if err != nil {
		t.Fatalf("PQ ZAP Call: %v", err)
	}
	if !bytes.Equal(resp.Body, wantPayload) {
		t.Fatalf("PQ ZAP response body = %q, want %q", resp.Body, wantPayload)
	}

	// 2. Negative path: classical-only X25519 client rejected by PQ server.
	classicalClientCfg := &tls.Config{
		Certificates:     []tls.Certificate{pki.cert},
		RootCAs:          pki.caPool,
		ServerName:       "filer.hanzo.test",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	}
	cConn, cErr := tls.Dial("tcp", srv.Addr().String(), classicalClientCfg)
	if cErr == nil {
		// Force handshake / server post-handshake alert check.
		_ = cConn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 1)
		_, cErr = cConn.Read(buf)
		_ = cConn.Close()
	}
	if cErr == nil {
		t.Fatal("expected PQ server to reject classical-only X25519 client, but handshake/read succeeded")
	}

	// 3. Negative path: PQ client rejects classical-only X25519 server.
	classicalSrvCfg := &tls.Config{
		Certificates:     []tls.Certificate{pki.cert},
		ClientCAs:        pki.caPool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen classical server: %v", err)
	}
	defer rawLn.Close()
	classicalLn := tls.NewListener(rawLn, classicalSrvCfg)
	go func() {
		for {
			nc, err := classicalLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
			}(nc)
		}
	}()

	if badConn, err := transport.DialTLS("tcp", classicalLn.Addr().String(), cliCfg); err == nil {
		_ = badConn.Close()
		t.Fatal("expected PQ client DialTLS to reject classical-only X25519 server")
	}
}

package pb

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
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
	t.Setenv("HANZO_ZAP_PURE_PQ", "")
	util.GetViper().Set("zap.require_pq", false)
	util.GetViper().Set("zap.pure_pq", false)
	t.Cleanup(func() {
		util.GetViper().Set("zap.require_pq", false)
		util.GetViper().Set("zap.pure_pq", false)
	})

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
	if srvCfg.MinVersion != tls.VersionTLS13 || len(srvCfg.CurvePreferences) != 2 ||
		srvCfg.CurvePreferences[0] != tls.MLKEM1024 || srvCfg.CurvePreferences[1] != tls.X25519MLKEM768 {
		t.Fatalf("server TLS config not PQ-pinned: min=%x curves=%v", srvCfg.MinVersion, srvCfg.CurvePreferences)
	}

	cliCfg, err := MustPQClientTLSConfig(vp, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig: %v", err)
	}
	cliCfg.ServerName = "filer.hanzo.test"
	if cliCfg.MinVersion != tls.VersionTLS13 || len(cliCfg.CurvePreferences) != 2 ||
		cliCfg.CurvePreferences[0] != tls.MLKEM1024 || cliCfg.CurvePreferences[1] != tls.X25519MLKEM768 {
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

func generateTestMLDSA65PKI(t *testing.T, cn string) testPKI {
	t.Helper()
	return generateSuitePKI(t, cn, mldsa.MLDSA65(), mldsa.MLDSA65())
}

func generateSuitePKI(t *testing.T, cn string, leafParams, issuerParams mldsa.Parameters) testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(issuerParams)
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-pure-pq-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create ML-DSA-65 ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ML-DSA-65 ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}

	leafKey, err := mldsa.GenerateKey(leafParams)
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(leaf): %v", err)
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
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create ML-DSA-65 leaf cert: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal ML-DSA-65 leaf key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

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
		t.Fatalf("X509KeyPair(ML-DSA-65): %v", err)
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

func TestPurePQ_EnvAndViper(t *testing.T) {
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "")
	t.Setenv("HANZO_ZAP_PURE_PQ", "")
	util.GetViper().Set("zap.require_pq", false)
	util.GetViper().Set("zap.pure_pq", false)
	t.Cleanup(func() {
		util.GetViper().Set("zap.require_pq", false)
		util.GetViper().Set("zap.pure_pq", false)
	})

	if PurePQ() {
		t.Fatal("expected PurePQ() == false by default")
	}

	for _, val := range []string{"1", "true", "TRUE", "yes", "Yes"} {
		t.Setenv("HANZO_ZAP_PURE_PQ", val)
		if !PurePQ() || !RequirePQ() {
			t.Fatalf("expected PurePQ() && RequirePQ() == true for HANZO_ZAP_PURE_PQ=%q", val)
		}
	}

	t.Setenv("HANZO_ZAP_PURE_PQ", "0")
	if PurePQ() {
		t.Fatal("expected PurePQ() == false for HANZO_ZAP_PURE_PQ=0")
	}

	util.GetViper().Set("zap.pure_pq", true)
	if !PurePQ() || !RequirePQ() {
		t.Fatal("expected PurePQ() && RequirePQ() == true when viper zap.pure_pq=true")
	}
}

func TestPurePQZapRoundtrip_MLKEM1024_MLDSA65_AndRejectsP256CertAndKEM(t *testing.T) {
	t.Setenv("HANZO_ZAP_PURE_PQ", "true")
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "")

	pqPKI := generateTestMLDSA65PKI(t, "filer.purepq.hanzo.test")
	p256PKI := generateTestPKI(t, "filer.purepq.hanzo.test")

	// 0. Fail closed when certs are missing under HANZO_ZAP_PURE_PQ=true.
	emptyVP := &util.ViperProxy{Viper: viper.New()}
	if cfg, err := MustPQServerTLSConfig(emptyVP, "grpc.filer"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("MustPQServerTLSConfig missing certs under PurePQ = (%v, %v), want ErrPurePQRequired", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(emptyVP, "grpc.filer"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("MustPQClientTLSConfig missing certs under PurePQ = (%v, %v), want ErrPurePQRequired", cfg, err)
	}

	// 1. Fail closed when P-256 cert is configured under HANZO_ZAP_PURE_PQ=true.
	vP256 := viper.New()
	vP256.Set("grpc.ca", p256PKI.caPath)
	vP256.Set("grpc.filer.cert", p256PKI.certPath)
	vP256.Set("grpc.filer.key", p256PKI.keyPath)
	vpP256 := &util.ViperProxy{Viper: vP256}
	if cfg, err := MustPQServerTLSConfig(vpP256, "grpc.filer"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("MustPQServerTLSConfig(P-256 cert) under PurePQ = (%v, %v), want ErrPurePQRequired", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(vpP256, "grpc.filer"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("MustPQClientTLSConfig(P-256 cert) under PurePQ = (%v, %v), want ErrPurePQRequired", cfg, err)
	}

	// 2. Build Pure-PQ ML-DSA-65 configs and verify exclusive MLKEM1024 curve pin.
	vPQ := viper.New()
	vPQ.Set("grpc.ca", pqPKI.caPath)
	vPQ.Set("grpc.filer.cert", pqPKI.certPath)
	vPQ.Set("grpc.filer.key", pqPKI.keyPath)
	vPQ.Set("grpc.filer.allowed_commonNames", "filer.purepq.hanzo.test")
	vpPQ := &util.ViperProxy{Viper: vPQ}

	srvCfg, err := MustPQServerTLSConfig(vpPQ, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig(ML-DSA-65): %v", err)
	}
	if srvCfg.MinVersion != tls.VersionTLS13 || len(srvCfg.CurvePreferences) != 1 || srvCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("pure-PQ server TLS config not MLKEM1024-only: min=%x curves=%v", srvCfg.MinVersion, srvCfg.CurvePreferences)
	}

	cliCfg, err := MustPQClientTLSConfig(vpPQ, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig(ML-DSA-65): %v", err)
	}
	cliCfg.ServerName = "filer.purepq.hanzo.test"
	if cliCfg.MinVersion != tls.VersionTLS13 || len(cliCfg.CurvePreferences) != 1 || cliCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("pure-PQ client TLS config not MLKEM1024-only: min=%x curves=%v", cliCfg.MinVersion, cliCfg.CurvePreferences)
	}

	wantPayload := []byte("pure-pq-mlkem1024-mldsa65-ok")
	dispatch := func(env []byte) ([]byte, error) {
		c, err := rpc.ParseRequest(env)
		if err != nil {
			return nil, err
		}
		return rpc.BuildResponse(rpc.StatusOK, c.PromiseID, wantPayload), nil
	}

	srv, err := transport.ListenStreamPurePQ("tcp", "127.0.0.1:0", srvCfg, dispatch, nil)
	if err != nil {
		t.Fatalf("ListenStreamPurePQ: %v", err)
	}
	defer srv.Close()

	// 3. Positive path: Pure-PQ MLKEM1024 + ML-DSA-65 succeeds end-to-end.
	conn, err := transport.DialPurePQ("tcp", srv.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("DialPurePQ: %v", err)
	}
	defer conn.Close()

	st := conn.TLS()
	if st == nil || st.CurveID != tls.MLKEM1024 {
		t.Fatalf("expected negotiated curve MLKEM1024, got %+v", st)
	}
	if err := transport.VerifyPurePQTLSState(st); err != nil {
		t.Fatalf("VerifyPurePQTLSState failed on pure-PQ conn: %v", err)
	}
	if err := VerifyZapConnPQ(conn); err != nil {
		t.Fatalf("VerifyZapConnPQ failed on pure-PQ conn: %v", err)
	}
	if _, err := NewVerifiedZapFilerClient(conn); err != nil {
		t.Fatalf("NewVerifiedZapFilerClient failed on pure-PQ conn: %v", err)
	}
	callEnv := rpc.BuildRequest(rpc.Call{
		Method:    1,
		PromiseID: conn.NextPromiseID(),
		Payload:   []byte("ping-pure-pq"),
	})
	resp, err := conn.Call(callEnv)
	if err != nil {
		t.Fatalf("Pure-PQ ZAP Call: %v", err)
	}
	if !bytes.Equal(resp.Body, wantPayload) {
		t.Fatalf("Pure-PQ ZAP response = %q, want %q", resp.Body, wantPayload)
	}

	// 4. Negative path: client offering only P-256 KEM (with ML-DSA-65 cert) is rejected by Pure-PQ server.
	p256KEMClient := &tls.Config{
		Certificates:     []tls.Certificate{pqPKI.cert},
		RootCAs:          pqPKI.caPool,
		ServerName:       "filer.purepq.hanzo.test",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
	}
	cConn, cErr := tls.Dial("tcp", srv.Addr().String(), p256KEMClient)
	if cErr == nil {
		_ = cConn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 1)
		_, cErr = cConn.Read(buf)
		_ = cConn.Close()
	}
	if cErr == nil {
		t.Fatal("expected Pure-PQ server to reject P-256 KEM client")
	}

	// 5. Negative path: client offering X25519MLKEM768 hybrid is rejected by Pure-PQ server.
	hybridClient := &tls.Config{
		Certificates:     []tls.Certificate{pqPKI.cert},
		RootCAs:          pqPKI.caPool,
		ServerName:       "filer.purepq.hanzo.test",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
	hConn, hErr := tls.Dial("tcp", srv.Addr().String(), hybridClient)
	if hErr == nil {
		_ = hConn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 1)
		_, hErr = hConn.Read(buf)
		_ = hConn.Close()
	}
	if hErr == nil {
		t.Fatal("expected Pure-PQ server to reject X25519MLKEM768 hybrid client")
	}

	// 6. Negative path: Pure-PQ client rejects server presenting P-256 cert even with MLKEM1024 KEM.
	p256SrvCfg := &tls.Config{
		Certificates:     []tls.Certificate{p256PKI.cert},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen P-256 cert server: %v", err)
	}
	defer rawLn.Close()
	p256Ln := tls.NewListener(rawLn, p256SrvCfg)
	go func() {
		for {
			nc, err := p256Ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
			}(nc)
		}
	}()

	cliTrustP256 := cliCfg.Clone()
	cliTrustP256.RootCAs = p256PKI.caPool
	if badConn, err := transport.DialPurePQ("tcp", p256Ln.Addr().String(), cliTrustP256); err == nil {
		_ = badConn.Close()
		t.Fatal("expected Pure-PQ client to reject server presenting P-256 cert even over MLKEM1024")
	}

	// 7. Negative path: Pure-PQ client rejects server offering P-256 KEM even with ML-DSA-65 cert.
	p256KEMSrvCfg := &tls.Config{
		Certificates:     []tls.Certificate{pqPKI.cert},
		ClientCAs:        pqPKI.caPool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.CurveP256},
	}
	rawLn2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen P-256 KEM server: %v", err)
	}
	defer rawLn2.Close()
	p256KEMLn := tls.NewListener(rawLn2, p256KEMSrvCfg)
	go func() {
		for {
			nc, err := p256KEMLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
			}(nc)
		}
	}()

	if badConn, err := transport.DialPurePQ("tcp", p256KEMLn.Addr().String(), cliCfg); err == nil {
		_ = badConn.Close()
		t.Fatal("expected Pure-PQ client to reject server offering P-256 KEM")
	}
}

func TestFleetSuiteTLS(t *testing.T) {
	const suite = "HANZO_PQ_CRYPTO_SUITE"
	const name = "fleet.s3.test"
	const component = "grpc.filer"
	t.Setenv(suite, "mlkem1024-mldsa65")
	if !PurePQ() || !RequirePQ() {
		t.Fatal("fleet suite must require pure PQ")
	}
	config := func(pki testPKI) *util.ViperProxy {
		v := viper.New()
		v.Set(component+".cert", pki.certPath)
		v.Set(component+".key", pki.keyPath)
		v.Set("grpc.ca", pki.caPath)
		return &util.ViperProxy{Viper: v}
	}
	reject := func(c *util.ViperProxy) {
		t.Helper()
		for _, makeTLS := range []func(*util.ViperProxy, string) (*tls.Config, error){MustPQClientTLSConfig, MustPQServerTLSConfig} {
			if cfg, err := makeTLS(c, component); cfg != nil || !errors.Is(err, transport.ErrPurePQRequired) {
				t.Fatalf("expected pure PQ error, got %v", err)
			}
		}
	}
	reject(nil)
	missing := config(generateTestMLDSA65PKI(t, name))
	missing.Set("grpc.ca", "")
	reject(missing)
	reject(config(generateSuitePKI(t, name, mldsa.MLDSA44(), mldsa.MLDSA65())))
	reject(config(generateSuitePKI(t, name, mldsa.MLDSA87(), mldsa.MLDSA65())))
	reject(config(generateSuitePKI(t, name, mldsa.MLDSA65(), mldsa.MLDSA44())))
	for _, issuer := range []mldsa.Parameters{mldsa.MLDSA65(), mldsa.MLDSA87()} {
		v := config(generateSuitePKI(t, name, mldsa.MLDSA65(), issuer))
		srv, err := MustPQServerTLSConfig(v, component)
		if err != nil {
			t.Fatal(err)
		}
		cli, err := MustPQClientTLSConfig(v, component)
		if err != nil {
			t.Fatal(err)
		}
		if srv.ClientAuth != tls.RequireAndVerifyClientCert || cli.RootCAs == nil || !cli.SessionTicketsDisabled || !srv.SessionTicketsDisabled {
			t.Fatal("incomplete fleet policy")
		}
		cli.ServerName = name
		a, b := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		if err := a.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := b.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		server, client := tls.Server(a, srv), tls.Client(b, cli)
		done := make(chan error, 1)
		go func() { done <- server.Handshake() }()
		err = client.Handshake()
		if err != nil {
			a.Close()
			b.Close()
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			a.Close()
			b.Close()
			t.Fatal(err)
		}
		a.Close()
		b.Close()
		for _, state := range []tls.ConnectionState{client.ConnectionState(), server.ConnectionState()} {
			if state.CurveID != tls.MLKEM1024 || len(state.VerifiedChains) == 0 || len(state.LocalCertificate) == 0 {
				t.Fatal("missing verified mutual ML-KEM-1024 handshake")
			}
		}
	}
	valid := config(generateTestMLDSA65PKI(t, name))
	for _, flag := range []string{"HANZO_ZAP_PURE_PQ", "HANZO_ZAP_REQUIRE_PQ"} {
		t.Run(flag, func(t *testing.T) { t.Setenv(flag, "false"); reject(valid) })
	}
	for _, invalid := range []string{"", "unknown"} {
		t.Setenv(suite, invalid)
		reject(valid)
	}
}

func TestPurePQForComponent_S3ZapListenerIsolatedFromClient(t *testing.T) {
	t.Setenv("HANZO_ZAP_PURE_PQ", "")
	t.Setenv("HANZO_ZAP_REQUIRE_PQ", "")
	t.Setenv("S3_ZAP_PURE_PQ", "true")

	pki := generateTestMLDSA65PKI(t, "s3.hanzo.svc.cluster.local")
	vp := &util.ViperProxy{Viper: viper.New()}
	vp.Set("grpc.s3.cert", pki.certPath)
	vp.Set("grpc.s3.key", pki.keyPath)
	vp.Set("grpc.ca", pki.caPath)

	if !PurePQForComponent(vp, "grpc.s3") {
		t.Fatal("expected PurePQForComponent(grpc.s3)=true when S3_ZAP_PURE_PQ=true")
	}
	if PurePQForComponent(vp, "grpc.client") {
		t.Fatal("expected PurePQForComponent(grpc.client)=false when only S3_ZAP_PURE_PQ=true")
	}

	srvCfg, err := MustPQServerTLSConfig(vp, "grpc.s3")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig(grpc.s3): %v", err)
	}
	if srvCfg == nil || len(srvCfg.CurvePreferences) != 1 || srvCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("expected strict MLKEM1024-only CurvePreferences for grpc.s3, got %v", srvCfg.CurvePreferences)
	}
	if srvCfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("expected RequireAndVerifyClientCert, got %v", srvCfg.ClientAuth)
	}

	// Internal grpc.client without certs remains nil (plaintext loopback/headless filer)
	// so rolling updates of :18901/:18911 never break internal filer RPC.
	cliCfg, err := MustPQClientTLSConfig(vp, "grpc.client")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig(grpc.client) should not fail when only S3_ZAP_PURE_PQ=true: %v", err)
	}
	if cliCfg != nil {
		t.Fatalf("expected nil grpc.client TLS config when unconfigured, got %+v", cliCfg)
	}

	// Classical P-256 cert must still fail closed on grpc.s3 under S3_ZAP_PURE_PQ=true.
	classical := generateTestPKI(t, "s3.hanzo.svc.cluster.local")
	vpBad := &util.ViperProxy{Viper: viper.New()}
	vpBad.Set("grpc.s3.cert", classical.certPath)
	vpBad.Set("grpc.s3.key", classical.keyPath)
	vpBad.Set("grpc.ca", classical.caPath)
	if _, err := MustPQServerTLSConfig(vpBad, "grpc.s3"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired for classical cert under S3_ZAP_PURE_PQ=true, got %v", err)
	}
}

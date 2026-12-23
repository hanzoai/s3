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

func TestRequirePQ_Unconditional(t *testing.T) {
	if !RequirePQ() || !PurePQ() {
		t.Fatal("expected RequirePQ() && PurePQ() == true unconditionally")
	}
}

func TestMustPQClientTLSConfig_ServerName(t *testing.T) {
	pki := generateTestMLDSA65PKI(t, "hanzo-pq-zap.internal")
	v := viper.New()
	v.Set("grpc.ca", pki.caPath)
	v.Set("grpc.master.cert", pki.certPath)
	v.Set("grpc.master.key", pki.keyPath)
	v.Set("grpc.server_name", "hanzo-pq-zap.internal")
	vp := &util.ViperProxy{Viper: v}

	cfg, err := MustPQClientTLSConfig(vp, "grpc.master")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig: %v", err)
	}
	if cfg.ServerName != "hanzo-pq-zap.internal" {
		t.Fatalf("ServerName = %q, want %q", cfg.ServerName, "hanzo-pq-zap.internal")
	}

	v2 := viper.New()
	v2.Set("grpc.ca", pki.caPath)
	v2.Set("grpc.master.cert", pki.certPath)
	v2.Set("grpc.master.key", pki.keyPath)
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "hanzo-pq-zap.internal")
	cfg2, err := MustPQClientTLSConfig(&util.ViperProxy{Viper: v2}, "grpc.master")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig env fallback: %v", err)
	}
	if cfg2.ServerName != "hanzo-pq-zap.internal" {
		t.Fatalf("ServerName env fallback = %q, want %q", cfg2.ServerName, "hanzo-pq-zap.internal")
	}
}

func TestMustPQTLSConfig_FailClosedWhenCertsMissing(t *testing.T) {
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

func TestPQZapRoundtrip_MLKEM1024_AndRejectsHybridAndClassical(t *testing.T) {
	pki := generateTestMLDSA65PKI(t, "filer.hanzo.test")

	v := viper.New()
	v.Set("grpc.ca", pki.caPath)
	v.Set("grpc.filer.cert", pki.certPath)
	v.Set("grpc.filer.key", pki.keyPath)
	v.Set("grpc.filer.allowed_commonNames", "filer.hanzo.test")
	vp := &util.ViperProxy{Viper: v}

	srvCfg, err := MustPQServerTLSConfig(vp, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig: %v", err)
	}
	if srvCfg.MinVersion != tls.VersionTLS13 || len(srvCfg.CurvePreferences) != 1 ||
		srvCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("server TLS config not strict MLKEM1024-pinned: min=%x curves=%v", srvCfg.MinVersion, srvCfg.CurvePreferences)
	}

	cliCfg, err := MustPQClientTLSConfig(vp, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig: %v", err)
	}
	cliCfg.ServerName = "filer.hanzo.test"
	if cliCfg.MinVersion != tls.VersionTLS13 || len(cliCfg.CurvePreferences) != 1 ||
		cliCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("client TLS config not strict MLKEM1024-pinned: min=%x curves=%v", cliCfg.MinVersion, cliCfg.CurvePreferences)
	}

	wantPayload := []byte("pure-pq-zap-mlkem1024-mldsa65-ok")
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

	// 1. Positive path: Pure-PQ client <-> Pure-PQ server succeeds with MLKEM1024 + ML-DSA-65.
	conn, err := transport.DialPurePQ("tcp", srv.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("DialPurePQ: %v", err)
	}
	defer conn.Close()

	if err := transport.VerifyPurePQTLSState(conn.TLS()); err != nil {
		t.Fatalf("VerifyPurePQTLSState failed on Pure-PQ connection: %v", err)
	}
	if err := VerifyZapConnPQ(conn); err != nil {
		t.Fatalf("VerifyZapConnPQ failed on Pure-PQ connection: %v", err)
	}
	if _, err := NewVerifiedZapFilerClient(conn); err != nil {
		t.Fatalf("NewVerifiedZapFilerClient failed on Pure-PQ connection: %v", err)
	}
	callEnv := rpc.BuildRequest(rpc.Call{
		Method:    1,
		PromiseID: conn.NextPromiseID(),
		Payload:   []byte("ping"),
	})
	resp, err := conn.Call(callEnv)
	if err != nil {
		t.Fatalf("Pure-PQ ZAP Call: %v", err)
	}
	if !bytes.Equal(resp.Body, wantPayload) {
		t.Fatalf("Pure-PQ ZAP response body = %q, want %q", resp.Body, wantPayload)
	}

	// 2. Negative path: classical X25519 and hybrid X25519MLKEM768 clients rejected by Pure-PQ server.
	for _, curve := range []tls.CurveID{tls.X25519, tls.CurveP256, tls.X25519MLKEM768} {
		badClientCfg := &tls.Config{
			Certificates:     []tls.Certificate{pki.cert},
			RootCAs:          pki.caPool,
			ServerName:       "filer.hanzo.test",
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{curve},
		}
		cConn, cErr := tls.Dial("tcp", srv.Addr().String(), badClientCfg)
		if cErr == nil {
			_ = cConn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			buf := make([]byte, 1)
			_, cErr = cConn.Read(buf)
			_ = cConn.Close()
		}
		if cErr == nil {
			t.Fatalf("expected Pure-PQ server to reject curve %v client, but handshake/read succeeded", curve)
		}
	}

	// 3. Negative path: plaintext TCP client rejected by Pure-PQ server.
	rawConn, err := net.DialTimeout("tcp", srv.Addr().String(), time.Second)
	if err == nil {
		_ = rawConn.SetDeadline(time.Now().Add(500 * time.Millisecond))
		_, _ = rawConn.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
		buf := make([]byte, 64)
		_, rErr := rawConn.Read(buf)
		_ = rawConn.Close()
		if rErr == nil {
			// Server may send a TLS alert and close; verify it doesn't serve a ZAP frame.
			t.Logf("raw TCP received TLS alert bytes before close (expected)")
		}
	}

	// 4. Negative path: Pure-PQ client rejects classical-only X25519 and hybrid X25519MLKEM768 servers.
	for _, curve := range []tls.CurveID{tls.X25519, tls.X25519MLKEM768} {
		badSrvCfg := &tls.Config{
			Certificates:     []tls.Certificate{pki.cert},
			ClientCAs:        pki.caPool,
			ClientAuth:       tls.RequireAndVerifyClientCert,
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{curve},
		}
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen non-pure-PQ server: %v", err)
		}
		badLn := tls.NewListener(rawLn, badSrvCfg)
		go func() {
			for {
				nc, err := badLn.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_ = c.(*tls.Conn).Handshake()
				}(nc)
			}
		}()
		if badConn, err := transport.DialPurePQ("tcp", badLn.Addr().String(), cliCfg); err == nil {
			_ = badConn.Close()
			_ = rawLn.Close()
			t.Fatalf("expected Pure-PQ client DialPurePQ to reject curve %v server", curve)
		}
		_ = rawLn.Close()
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

func TestPurePQZapRoundtrip_MLKEM1024_MLDSA65_AndRejectsP256CertAndKEM(t *testing.T) {
	pqPKI := generateTestMLDSA65PKI(t, "filer.purepq.hanzo.test")
	p256PKI := generateTestPKI(t, "filer.purepq.hanzo.test")

	// 0. Fail closed when certs are missing.
	emptyVP := &util.ViperProxy{Viper: viper.New()}
	if cfg, err := MustPQServerTLSConfig(emptyVP, "grpc.filer"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("MustPQServerTLSConfig missing certs under PurePQ = (%v, %v), want ErrPurePQRequired", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(emptyVP, "grpc.filer"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("MustPQClientTLSConfig missing certs under PurePQ = (%v, %v), want ErrPurePQRequired", cfg, err)
	}

	// 1. Fail closed when P-256 cert is configured.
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
	const name = "fleet.s3.test"
	const component = "grpc.filer"
	if !PurePQ() || !RequirePQ() {
		t.Fatal("fleet suite must require pure PQ unconditionally")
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
}

func TestS3ZapListenerUnconditionalPurePQDefault(t *testing.T) {
	pki := generateTestMLDSA65PKI(t, "s3.hanzo.svc.cluster.local")
	vp := &util.ViperProxy{Viper: viper.New()}
	vp.Set("grpc.s3.cert", pki.certPath)
	vp.Set("grpc.s3.key", pki.keyPath)
	vp.Set("grpc.ca", pki.caPath)

	// Zero opt-in env flags required: mounting TLS certs on grpc.s3 unconditionally
	// produces Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA).
	srvCfg, err := MustPQServerTLSConfig(vp, "grpc.s3")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig(grpc.s3): %v", err)
	}
	if srvCfg == nil || len(srvCfg.CurvePreferences) != 1 || srvCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("expected strict MLKEM1024-only CurvePreferences for grpc.s3 by default, got %v", srvCfg.CurvePreferences)
	}
	if srvCfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("expected RequireAndVerifyClientCert, got %v", srvCfg.ClientAuth)
	}

	// Internal grpc.client without certs MUST ALSO fail closed (no plaintext fallback).
	if cliCfg, err := MustPQClientTLSConfig(vp, "grpc.client"); !errors.Is(err, transport.ErrPurePQRequired) || cliCfg != nil {
		t.Fatalf("MustPQClientTLSConfig(grpc.client) when unconfigured = (%v, %v), want ErrPurePQRequired", cliCfg, err)
	}

	// Classical P-256 cert MUST fail closed unconditionally on grpc.s3 with zero env flags.
	classical := generateTestPKI(t, "s3.hanzo.svc.cluster.local")
	vpBad := &util.ViperProxy{Viper: viper.New()}
	vpBad.Set("grpc.s3.cert", classical.certPath)
	vpBad.Set("grpc.s3.key", classical.keyPath)
	vpBad.Set("grpc.ca", classical.caPath)
	if _, err := MustPQServerTLSConfig(vpBad, "grpc.s3"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired for classical cert on grpc.s3 by default, got %v", err)
	}
}

func stagePQBundleDir(t *testing.T, pki testPKI) string {
	t.Helper()
	dir := t.TempDir()
	for src, dst := range map[string]string{
		pki.caPath:   "ca.crt",
		pki.certPath: "tls.crt",
		pki.keyPath:  "tls.key",
	} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if err := os.WriteFile(filepath.Join(dir, dst), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
	}
	return dir
}

func TestDefaultPQTLSBundle_ZeroEnvResolution(t *testing.T) {
	if DefaultPQTLSPath != "/etc/hanzo/pq-zap-tls" {
		t.Fatalf("DefaultPQTLSPath = %q, want /etc/hanzo/pq-zap-tls", DefaultPQTLSPath)
	}
	if DefaultPQTLSServerName != "hanzo-pq-zap.internal" {
		t.Fatalf("DefaultPQTLSServerName = %q, want hanzo-pq-zap.internal", DefaultPQTLSServerName)
	}

	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")
	pki := generateTestMLDSA65PKI(t, DefaultPQTLSServerName)
	bundleDir := stagePQBundleDir(t, pki)

	emptyVP := &util.ViperProxy{Viper: viper.New()}
	components := []string{"grpc.master", "grpc.filer", "grpc.volume", "grpc.s3", "grpc.client"}

	// 1. Zero-env resolution works across all S3 gRPC/ZAP components and completes
	//    a real mutual Pure-PQ TLS 1.3 handshake with default ServerName.
	for _, component := range components {
		srvCfg, err := mustPQServerTLSConfig(emptyVP, component, bundleDir)
		if err != nil {
			t.Fatalf("mustPQServerTLSConfig(%s) zero-env: %v", component, err)
		}
		if len(srvCfg.CurvePreferences) != 1 || srvCfg.CurvePreferences[0] != tls.MLKEM1024 {
			t.Fatalf("server(%s) curves = %v, want [MLKEM1024]", component, srvCfg.CurvePreferences)
		}
		if srvCfg.ClientAuth != tls.RequireAndVerifyClientCert {
			t.Fatalf("server(%s) ClientAuth = %v, want RequireAndVerifyClientCert", component, srvCfg.ClientAuth)
		}

		cliCfg, err := mustPQClientTLSConfig(emptyVP, component, bundleDir)
		if err != nil {
			t.Fatalf("mustPQClientTLSConfig(%s) zero-env: %v", component, err)
		}
		if len(cliCfg.CurvePreferences) != 1 || cliCfg.CurvePreferences[0] != tls.MLKEM1024 {
			t.Fatalf("client(%s) curves = %v, want [MLKEM1024]", component, cliCfg.CurvePreferences)
		}
		if cliCfg.ServerName != DefaultPQTLSServerName {
			t.Fatalf("client(%s) ServerName = %q, want %q", component, cliCfg.ServerName, DefaultPQTLSServerName)
		}

		a, b := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		_ = a.SetDeadline(deadline)
		_ = b.SetDeadline(deadline)
		srvConn, cliConn := tls.Server(a, srvCfg), tls.Client(b, cliCfg)
		done := make(chan error, 1)
		go func() { done <- srvConn.Handshake() }()
		if err := cliConn.Handshake(); err != nil {
			a.Close()
			b.Close()
			t.Fatalf("zero-env mTLS handshake(%s) client: %v", component, err)
		}
		if err := <-done; err != nil {
			a.Close()
			b.Close()
			t.Fatalf("zero-env mTLS handshake(%s) server: %v", component, err)
		}
		if st := cliConn.ConnectionState(); st.CurveID != tls.MLKEM1024 || len(st.VerifiedChains) == 0 {
			a.Close()
			b.Close()
			t.Fatalf("zero-env handshake(%s) did not negotiate verified MLKEM1024: %+v", component, st)
		}
		a.Close()
		b.Close()
	}

	// 2. Explicit overrides still take precedence over the default bundle.
	customPKI := generateTestMLDSA65PKI(t, "custom.s3.override")
	overrideVP := &util.ViperProxy{Viper: viper.New()}
	overrideVP.Set("grpc.ca", customPKI.caPath)
	overrideVP.Set("grpc.master.cert", customPKI.certPath)
	overrideVP.Set("grpc.master.key", customPKI.keyPath)
	overrideVP.Set("grpc.server_name", "custom.s3.override")
	overrideCli, err := mustPQClientTLSConfig(overrideVP, "grpc.master", bundleDir)
	if err != nil {
		t.Fatalf("mustPQClientTLSConfig override: %v", err)
	}
	if overrideCli.ServerName != "custom.s3.override" {
		t.Fatalf("override ServerName = %q, want custom.s3.override", overrideCli.ServerName)
	}
	parsedLeaf, err := x509.ParseCertificate(overrideCli.Certificates[0].Certificate[0])
	if err != nil || parsedLeaf.Subject.CommonName != "custom.s3.override" {
		t.Fatalf("override leaf CN = %q (err=%v), want custom.s3.override", parsedLeaf.Subject.CommonName, err)
	}

	// 3. Explicit HANZO_ZAP_TLS_SERVER_NAME overrides default ServerName when auto-loading.
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "override.hanzo.internal")
	envSNCli, err := mustPQClientTLSConfig(emptyVP, "grpc.client", bundleDir)
	if err != nil {
		t.Fatalf("mustPQClientTLSConfig env ServerName: %v", err)
	}
	if envSNCli.ServerName != "override.hanzo.internal" {
		t.Fatalf("env override ServerName = %q, want override.hanzo.internal", envSNCli.ServerName)
	}

	// 4. Missing or incomplete default bundle fails closed.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := mustPQServerTLSConfig(emptyVP, "grpc.master", missingDir); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("missing default dir server err = %v, want ErrPurePQRequired", err)
	}
	if _, err := mustPQClientTLSConfig(emptyVP, "grpc.master", missingDir); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("missing default dir client err = %v, want ErrPurePQRequired", err)
	}
	incompleteDir := stagePQBundleDir(t, pki)
	if err := os.Remove(filepath.Join(incompleteDir, "ca.crt")); err != nil {
		t.Fatalf("remove ca.crt: %v", err)
	}
	if _, err := mustPQServerTLSConfig(emptyVP, "grpc.master", incompleteDir); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("incomplete default dir err = %v, want ErrPurePQRequired", err)
	}

	// 5. Classical non-ML-DSA bundle in default dir fails closed.
	classicalDir := stagePQBundleDir(t, generateTestPKI(t, DefaultPQTLSServerName))
	if _, err := mustPQServerTLSConfig(emptyVP, "grpc.s3", classicalDir); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("classical default bundle server err = %v, want ErrPurePQRequired", err)
	}
	if _, err := mustPQClientTLSConfig(emptyVP, "grpc.s3", classicalDir); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("classical default bundle client err = %v, want ErrPurePQRequired", err)
	}
}

// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package command

import (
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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/zaphttpserver"
	"zap-proto.io/go/transport"
)

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestResolveS3TransportPolicy(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("HANZO_ZAP_REQUIRE_PQ", "")
		t.Setenv("S3_ALLOW_PLAINTEXT_HTTP", "")
		t.Setenv("S3_ZAP_HTTP_PORT", "")
		t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "")
		t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")
	}

	t.Run("default_unset_env_is_strict_pure_pq_and_fails_closed_without_zap_ports", func(t *testing.T) {
		clearEnv(t)
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		_, err := resolveS3TransportPolicy(opts)
		if err == nil || !strings.Contains(err.Error(), "HANZO_ZAP_REQUIRE_PQ") {
			t.Fatalf("expected fail-closed Strict Pure-PQ default error when unset env and zero ZAP ports, got %v", err)
		}
	})

	t.Run("default_unset_env_disables_plaintext_http_with_zap_http_port", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ZAP_HTTP_PORT", "19005")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !p.RequirePQ || p.StartPlaintextHTTP || p.NeedMainPortListen || p.AllowPlaintextHTTP {
			t.Fatalf("expected Strict Pure-PQ default with plaintext HTTP disabled, got %+v", p)
		}
		if p.AllowHybridCrypto || p.AllowLegacyCrypto {
			t.Fatalf("expected hybrid/legacy crypto disabled by default, got %+v", p)
		}
		if p.ZapHTTPPort != 19005 || p.ZapObjectPort != 18901 {
			t.Fatalf("unexpected ZAP ports: %+v", p)
		}
	})

	t.Run("default_unset_env_allows_zap_object_port_only_with_plaintext_disabled", func(t *testing.T) {
		clearEnv(t)
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !p.RequirePQ || p.StartPlaintextHTTP || p.NeedMainPortListen || p.ZapObjectPort != 18901 {
			t.Fatalf("unexpected policy: %+v", p)
		}
	})

	t.Run("env_S3_ZAP_HTTP_PORT_and_flag_override", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ZAP_HTTP_PORT", "19005")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.ZapHTTPPort != 19005 {
			t.Fatalf("ZapHTTPPort = %d, want 19005", p.ZapHTTPPort)
		}

		// Explicit CLI flag overrides S3_ZAP_HTTP_PORT.
		opts.zapHttpPort = intPtr(19006)
		p, err = resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.ZapHTTPPort != 19006 {
			t.Fatalf("ZapHTTPPort = %d, want 19006", p.ZapHTTPPort)
		}
	})

	t.Run("invalid_S3_ZAP_HTTP_PORT_fails_closed", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ZAP_HTTP_PORT", "not-a-port")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		if _, err := resolveS3TransportPolicy(opts); err == nil {
			t.Fatal("expected error for invalid S3_ZAP_HTTP_PORT, got nil")
		}
	})

	t.Run("explicit_HANZO_ZAP_REQUIRE_PQ_true_fails_closed_without_zap_ports", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HANZO_ZAP_REQUIRE_PQ", "true")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		_, err := resolveS3TransportPolicy(opts)
		if err == nil || !strings.Contains(err.Error(), "HANZO_ZAP_REQUIRE_PQ") {
			t.Fatalf("expected fail-closed HANZO_ZAP_REQUIRE_PQ error, got %v", err)
		}
	})

	t.Run("opt_in_S3_ALLOW_PLAINTEXT_HTTP_enables_plaintext_without_zap_ports", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ALLOW_PLAINTEXT_HTTP", "true")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !p.RequirePQ || !p.AllowPlaintextHTTP || !p.StartPlaintextHTTP || !p.NeedMainPortListen {
			t.Fatalf("expected plaintext HTTP enabled under S3_ALLOW_PLAINTEXT_HTTP=true, got %+v", p)
		}
	})

	t.Run("opt_in_S3_ALLOW_PLAINTEXT_HTTP_enables_staged_plaintext_alongside_zap", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ALLOW_PLAINTEXT_HTTP", "true")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapHttpPort:   intPtr(19005),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !p.RequirePQ || !p.StartPlaintextHTTP || !p.NeedMainPortListen || p.ZapHTTPPort != 19005 {
			t.Fatalf("expected staged plaintext + ZAP-HTTP enabled, got %+v", p)
		}
	})

	t.Run("opt_in_HANZO_ZAP_REQUIRE_PQ_false_enables_plaintext_http", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HANZO_ZAP_REQUIRE_PQ", "false")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.RequirePQ || !p.StartPlaintextHTTP || !p.NeedMainPortListen || p.ZapHTTPPort != 0 {
			t.Fatalf("expected plaintext HTTP enabled under HANZO_ZAP_REQUIRE_PQ=false, got %+v", p)
		}
	})

	t.Run("opt_in_hybrid_and_legacy_crypto_does_not_enable_plaintext_http", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "true")
		t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "true")
		t.Setenv("S3_ZAP_HTTP_PORT", "19005")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapHttpPort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !p.AllowHybridCrypto || !p.AllowLegacyCrypto {
			t.Fatalf("expected hybrid and legacy flags set, got %+v", p)
		}
		if !p.RequirePQ || p.StartPlaintextHTTP || p.NeedMainPortListen {
			t.Fatalf("hybrid/legacy TLS opt-in must NOT implicitly enable plaintext HTTP: %+v", p)
		}
	})

	t.Run("port_conflict_rejected", func(t *testing.T) {
		clearEnv(t)
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(19005),
			zapHttpPort:   intPtr(19005),
			tlsPrivateKey: strPtr(""),
		}
		if _, err := resolveS3TransportPolicy(opts); err == nil {
			t.Fatal("expected error when zap-http.port == zap.port")
		}
	})
}

func makeCommandMLDSA65PKI(t *testing.T) (dir, caFile, srvCert, srvKey string, cliTLS tls.Certificate, caPool *x509.CertPool) {
	t.Helper()
	dir = t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "s3-cmd-test-ca"},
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
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile = filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, caPEM, 0o600)
	caPool = x509.NewCertPool()
	caPool.AddCert(caCert)

	signLeaf := func(serial int64, cn string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     []string{"localhost", "hanzo-pq-zap.internal"},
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

	sCertPEM, sKeyPEM, _ := signLeaf(2, "s3-server", x509.ExtKeyUsageServerAuth)
	_, _, cliTLS = signLeaf(3, "ingress-client", x509.ExtKeyUsageClientAuth)
	srvCert = filepath.Join(dir, "tls.crt")
	srvKey = filepath.Join(dir, "tls.key")
	_ = os.WriteFile(srvCert, sCertPEM, 0o600)
	_ = os.WriteFile(srvKey, sKeyPEM, 0o600)
	return dir, caFile, srvCert, srvKey, cliTLS, caPool
}

func TestStartS3ZapHTTPServer_TLSResolutionAndFailClosed(t *testing.T) {
	dir, caFile, srvCert, srvKey, cliTLS, caPool := makeCommandMLDSA65PKI(t)

	// Clear viper grpc.s3 entries after test.
	v := util.GetViper()
	setViper := func(cert, key, ca string) {
		v.Lock()
		defer v.Unlock()
		v.Set("grpc.s3.cert", cert)
		v.Set("grpc.s3.key", key)
		v.Set("grpc.ca", ca)
	}
	prevCert := v.GetString("grpc.s3.cert")
	prevKey := v.GetString("grpc.s3.key")
	prevCA := v.GetString("grpc.ca")
	t.Cleanup(func() { setViper(prevCert, prevKey, prevCA) })

	// 1. Fail closed when neither viper nor env vars provide Pure-PQ certs.
	setViper("", "", "")
	for _, k := range []string{
		"S3_ZAP_TLS_CERT", "S3_ZAP_TLS_KEY", "S3_ZAP_TLS_CA",
		"HANZO_ZAP_TLS_CERT", "HANZO_ZAP_TLS_KEY", "HANZO_ZAP_TLS_CA",
		"HANZO_PQ_TLS_DIR", "HANZO_ALLOW_HYBRID_CRYPTO", "HANZO_ALLOW_LEGACY_CRYPTO",
	} {
		t.Setenv(k, "")
	}
	if _, err := startS3ZapHTTPServer("127.0.0.1", 0, http.NotFoundHandler()); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("startS3ZapHTTPServer(no certs) = %v, want ErrPurePQRequired", err)
	}

	// 2. Load from HANZO_PQ_TLS_DIR and complete Pure-PQ mTLS 1.3 handshake.
	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	srv, err := startS3ZapHTTPServer("127.0.0.1", 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatalf("startS3ZapHTTPServer(HANZO_PQ_TLS_DIR): %v", err)
	}
	defer func() { _ = srv.Close() }()

	conn, err := transport.DialPurePQ("tcp", srv.Addr().String(), transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cliTLS},
		RootCAs:      caPool,
		ServerName:   "hanzo-pq-zap.internal",
		NextProtos:   []string{zaphttpserver.ALPN},
	}))
	if err != nil {
		t.Fatalf("DialPurePQ(HANZO_PQ_TLS_DIR): %v", err)
	}
	if st := conn.TLS(); st.CurveID != tls.MLKEM1024 || st.NegotiatedProtocol != zaphttpserver.ALPN {
		t.Fatalf("unexpected TLS state: curve=%v alpn=%q", st.CurveID, st.NegotiatedProtocol)
	}
	_ = conn.Close()

	// 3. Load from viper grpc.s3.{cert,key} + grpc.ca (shared with -s3.zap.port=18901).
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	setViper(srvCert, srvKey, caFile)
	srv2, err := startS3ZapHTTPServer("127.0.0.1", 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatalf("startS3ZapHTTPServer(grpc.s3): %v", err)
	}
	defer func() { _ = srv2.Close() }()

	conn2, err := transport.DialPurePQ("tcp", srv2.Addr().String(), transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cliTLS},
		RootCAs:      caPool,
		ServerName:   "hanzo-pq-zap.internal",
		NextProtos:   []string{zaphttpserver.ALPN},
	}))
	if err != nil {
		t.Fatalf("DialPurePQ(grpc.s3): %v", err)
	}
	_ = conn2.Close()

	// 4. P-256 certs MUST be rejected even when hybrid AND legacy opt-in are enabled.
	p256Dir := t.TempDir()
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(P256): %v", err)
	}
	p256Tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		Subject:               pkix.Name{CommonName: "p256-banned"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	p256DER, err := x509.CreateCertificate(rand.Reader, p256Tmpl, p256Tmpl, p256Key.Public(), p256Key)
	if err != nil {
		t.Fatalf("CreateCertificate(P256): %v", err)
	}
	p256KeyDER, _ := x509.MarshalPKCS8PrivateKey(p256Key)
	p256CertFile := filepath.Join(p256Dir, "tls.crt")
	p256KeyFile := filepath.Join(p256Dir, "tls.key")
	p256CAFile := filepath.Join(p256Dir, "ca.crt")
	p256CertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p256DER})
	_ = os.WriteFile(p256CertFile, p256CertPEM, 0o600)
	_ = os.WriteFile(p256KeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p256KeyDER}), 0o600)
	_ = os.WriteFile(p256CAFile, p256CertPEM, 0o600)

	t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "true")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "true")
	setViper(p256CertFile, p256KeyFile, p256CAFile)
	if _, err := startS3ZapHTTPServer("127.0.0.1", 0, http.NotFoundHandler()); !errors.Is(err, zaphttpserver.ErrP256Banned) {
		t.Fatalf("startS3ZapHTTPServer(P-256 with hybrid+legacy opt-in) = %v, want ErrP256Banned", err)
	}
}

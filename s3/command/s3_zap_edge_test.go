// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package command

import (
	"bufio"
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
	"hanzo.ai/s3/s3/zapserver"
	zaplib "lux.network/zap"
	"zap-proto.io/go/transport"
)

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestResolveS3TransportPolicy(t *testing.T) {
	origHasBundle := hasPQTLSBundleFn
	t.Cleanup(func() { hasPQTLSBundleFn = origHasBundle })

	clearEnv := func(t *testing.T) {
		t.Helper()
		hasPQTLSBundleFn = func() bool { return false }
		t.Setenv("HANZO_ZAP_REQUIRE_PQ", "")
		t.Setenv("S3_ALLOW_PLAINTEXT_HTTP", "")
		t.Setenv("S3_ZAP_EDGE_PORT", "")
		t.Setenv("S3_ZAP_API_PORT", "")
		t.Setenv("S3_ZAP_HTTP_PORT", "")
		t.Setenv("HANZO_PQ_TLS_DIR", "")
		t.Setenv("HANZO_ALLOW_HYBRID_CRYPTO", "")
		t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")
	}

	t.Run("default_unset_env_is_strict_pure_pq_and_fails_closed_without_zap_ports", func(t *testing.T) {
		clearEnv(t)
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapEdgePort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		_, err := resolveS3TransportPolicy(opts)
		if err == nil || !strings.Contains(err.Error(), "HANZO_ZAP_REQUIRE_PQ") {
			t.Fatalf("expected fail-closed Strict Pure-PQ default error when unset env and zero ZAP ports, got %v", err)
		}
	})

	t.Run("defaults_to_18902_when_HANZO_PQ_TLS_DIR_certs_exist", func(t *testing.T) {
		clearEnv(t)
		dir, _, _, _, _, _ := makeCommandMLDSA65PKI(t)
		hasPQTLSBundleFn = zapserver.HasPQTLSBundle
		t.Setenv("HANZO_PQ_TLS_DIR", dir)
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapEdgePort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.ZapEdgePort != 18902 || p.ZapObjectPort != 18901 {
			t.Fatalf("expected default ZapEdgePort=18902 and ZapObjectPort=18901, got %+v", p)
		}
		if !p.RequirePQ || p.StartPlaintextHTTP || p.NeedMainPortListen {
			t.Fatalf("expected plaintext HTTP disabled by default, got %+v", p)
		}
	})

	t.Run("env_precedence_S3_ZAP_EDGE_PORT_API_PORT_and_deprecated_HTTP_PORT", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ZAP_HTTP_PORT", "18902")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapEdgePort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("deprecated alias error: %v", err)
		}
		if p.ZapEdgePort != 18902 || p.DeprecatedEnvAlias != "S3_ZAP_HTTP_PORT" {
			t.Fatalf("expected deprecated alias S3_ZAP_HTTP_PORT -> 18902, got %+v", p)
		}

		// S3_ZAP_API_PORT takes precedence over deprecated S3_ZAP_HTTP_PORT.
		t.Setenv("S3_ZAP_API_PORT", "18903")
		p, err = resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("S3_ZAP_API_PORT error: %v", err)
		}
		if p.ZapEdgePort != 18903 || p.DeprecatedEnvAlias != "" {
			t.Fatalf("expected S3_ZAP_API_PORT=18903, got %+v", p)
		}

		// S3_ZAP_EDGE_PORT takes precedence over S3_ZAP_API_PORT.
		t.Setenv("S3_ZAP_EDGE_PORT", "18904")
		p, err = resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("S3_ZAP_EDGE_PORT error: %v", err)
		}
		if p.ZapEdgePort != 18904 || p.DeprecatedEnvAlias != "" {
			t.Fatalf("expected S3_ZAP_EDGE_PORT=18904, got %+v", p)
		}

		// Explicit CLI flag overrides all env vars.
		opts.zapEdgePort = intPtr(18905)
		p, err = resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("CLI flag override error: %v", err)
		}
		if p.ZapEdgePort != 18905 {
			t.Fatalf("ZapEdgePort = %d, want 18905", p.ZapEdgePort)
		}
	})

	t.Run("invalid_S3_ZAP_EDGE_PORT_fails_closed", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ZAP_EDGE_PORT", "not-a-port")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapEdgePort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		if _, err := resolveS3TransportPolicy(opts); err == nil {
			t.Fatal("expected error for invalid S3_ZAP_EDGE_PORT, got nil")
		}
	})

	t.Run("opt_in_S3_ALLOW_PLAINTEXT_HTTP_enables_staged_plaintext_alongside_zap", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("S3_ALLOW_PLAINTEXT_HTTP", "true")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18901),
			zapEdgePort:   intPtr(18902),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !p.RequirePQ || !p.StartPlaintextHTTP || !p.NeedMainPortListen || p.ZapEdgePort != 18902 {
			t.Fatalf("expected staged plaintext + native ZAP edge enabled, got %+v", p)
		}
	})

	t.Run("opt_in_HANZO_ZAP_REQUIRE_PQ_false_enables_plaintext_http", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HANZO_ZAP_REQUIRE_PQ", "false")
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(0),
			zapEdgePort:   intPtr(0),
			tlsPrivateKey: strPtr(""),
		}
		p, err := resolveS3TransportPolicy(opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.RequirePQ || !p.StartPlaintextHTTP || !p.NeedMainPortListen || p.ZapEdgePort != 0 {
			t.Fatalf("expected plaintext HTTP enabled under HANZO_ZAP_REQUIRE_PQ=false, got %+v", p)
		}
	})

	t.Run("port_conflict_rejected", func(t *testing.T) {
		clearEnv(t)
		opts := &S3Options{
			port:          intPtr(9000),
			portHttps:     intPtr(0),
			zapPort:       intPtr(18902),
			zapEdgePort:   intPtr(18902),
			tlsPrivateKey: strPtr(""),
		}
		if _, err := resolveS3TransportPolicy(opts); err == nil {
			t.Fatal("expected error when zap-edge.port == zap.port")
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

func TestStartS3ZapEdgeServer_NativePQHealthzAndFailClosed(t *testing.T) {
	dir, caFile, srvCert, srvKey, cliTLS, caPool := makeCommandMLDSA65PKI(t)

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
	if _, err := startS3ZapEdgeServer("127.0.0.1", 0, http.NotFoundHandler()); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("startS3ZapEdgeServer(no certs) = %v, want ErrPurePQRequired", err)
	}

	// 2. Load from HANZO_PQ_TLS_DIR and complete native binary PQ ZAP /healthz -> Status=200.
	t.Setenv("HANZO_PQ_TLS_DIR", dir)
	srv, err := startS3ZapEdgeServer("127.0.0.1", 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("healthy"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	if err != nil {
		t.Fatalf("startS3ZapEdgeServer(HANZO_PQ_TLS_DIR): %v", err)
	}
	defer func() { _ = srv.Close() }()

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", srv.Addr().String(), transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cliTLS},
		RootCAs:      caPool,
		ServerName:   "localhost",
	}))
	if err != nil {
		t.Fatalf("Pure-PQ dial: %v", err)
	}
	defer conn.Close()

	if _, err := zapserver.WriteFrame(conn, nil, zapserver.BuildOpRequestBytes(zapserver.OpRequest{
		OpID: "GET /healthz",
	})); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	rawResp, err := zapserver.ReadFrameInto(bufio.NewReader(conn), nil, zapserver.DefaultMaxFrameSize)
	if err != nil {
		t.Fatalf("ReadFrameInto: %v", err)
	}
	msg, err := zaplib.Parse(rawResp)
	if err != nil {
		t.Fatalf("zap.Parse: %v", err)
	}
	opResp, err := zapserver.ReadOpResponse(msg)
	if err != nil {
		t.Fatalf("ReadOpResponse: %v", err)
	}
	if opResp.Status != http.StatusOK || string(opResp.Payload) != "healthy" {
		t.Fatalf("OpResponse = (status=%d payload=%q), want (200, \"healthy\")", opResp.Status, string(opResp.Payload))
	}

	// 3. Reject P-256 certs even when HANZO_ALLOW_LEGACY_CRYPTO=true.
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "true")
	p256Key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p256Tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		Subject:               pkix.Name{CommonName: "p256-leaf"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	p256DER, _ := x509.CreateCertificate(rand.Reader, p256Tmpl, p256Tmpl, p256Key.Public(), p256Key)
	p256KeyDER, _ := x509.MarshalPKCS8PrivateKey(p256Key)
	p256Dir := t.TempDir()
	p256CertPath := filepath.Join(p256Dir, "tls.crt")
	p256KeyPath := filepath.Join(p256Dir, "tls.key")
	p256CAPath := filepath.Join(p256Dir, "ca.crt")
	_ = os.WriteFile(p256CertPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p256DER}), 0o600)
	_ = os.WriteFile(p256KeyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p256KeyDER}), 0o600)
	_ = os.WriteFile(p256CAPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p256DER}), 0o600)
	setViper(p256CertPath, p256KeyPath, p256CAPath)
	if _, err := startS3ZapEdgeServer("127.0.0.1", 0, http.NotFoundHandler()); !errors.Is(err, zapserver.ErrP256Banned) {
		t.Fatalf("startS3ZapEdgeServer(P-256) = %v, want ErrP256Banned", err)
	}

	// 4. Explicit viper grpc.s3 certs work under Strict Pure-PQ.
	t.Setenv("HANZO_ALLOW_LEGACY_CRYPTO", "")
	setViper(srvCert, srvKey, caFile)
	srv2, err := startS3ZapEdgeServer("127.0.0.1", 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	if err != nil {
		t.Fatalf("startS3ZapEdgeServer(viper grpc.s3): %v", err)
	}
	_ = srv2.Close()
}

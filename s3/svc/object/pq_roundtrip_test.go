// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

// selfSignedTLS mints an in-memory P-256 cert for 127.0.0.1 for hybrid PQ-TLS
// and negative Pure-PQ tests.
func selfSignedTLS(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "s3.test"},
		NotBefore:             time.Unix(1, 0),
		NotAfter:              time.Unix(1<<31, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"s3.test"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

// mintMLDSA65PKI mints a complete Pure-PQ FIPS 204 ML-DSA-65 CA, server cert,
// and client cert for mTLS tests.
func mintMLDSA65PKI(t *testing.T, serverCN, clientCN string) (serverCert, clientCert tls.Certificate, caPool *x509.CertPool) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-s3-purepq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create ML-DSA-65 CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ML-DSA-65 CA cert: %v", err)
	}

	mintLeaf := func(serial int64, cn string, eku x509.ExtKeyUsage) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost", cn},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create ML-DSA-65 leaf %s: %v", cn, err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("parse ML-DSA-65 leaf %s: %v", cn, err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return mintLeaf(2, serverCN, x509.ExtKeyUsageServerAuth),
		mintLeaf(3, clientCN, x509.ExtKeyUsageClientAuth),
		pool
}

// TestRoundTrip_PQ proves ServeTLS/DialTLS unconditionally enforce Pure-PQ mTLS
// 1.3 (MLKEM1024 + ML-DSA-65) and reject classical certs / missing ClientCAs.
func TestRoundTrip_PQ(t *testing.T) {
	store := newMemStore()
	p256Cert, p256Pool := selfSignedTLS(t)
	if _, err := ServeTLS("tcp", "127.0.0.1:0", store, &tls.Config{
		Certificates: []tls.Certificate{p256Cert},
		ClientCAs:    p256Pool,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServeTLS(P-256) = %v, want ErrPurePQRequired", err)
	}

	srvCert, cliCert, pool := mintMLDSA65PKI(t, "s3.test", "s3-client.test")
	if _, err := ServeTLS("tcp", "127.0.0.1:0", store, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServeTLS(missing ClientCAs) = %v, want ErrPurePQRequired", err)
	}

	srv, err := ServeTLS("tcp", "127.0.0.1:0", store, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
	})
	if err != nil {
		t.Fatalf("ServeTLS: %v", err)
	}
	defer srv.Close()

	cli, err := DialTLS("tcp", srv.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pool,
		ServerName:   "s3.test",
	})
	if err != nil {
		t.Fatalf("DialTLS: %v", err)
	}
	defer cli.Close()

	if err := cli.VerifyPurePQ(); err != nil {
		t.Fatalf("VerifyPurePQ failed: %v", err)
	}
	if st := cli.TLSState(); st == nil || st.CurveID != tls.MLKEM1024 || st.Version != tls.VersionTLS13 {
		t.Fatalf("unexpected TLS state on ServeTLS/DialTLS: %+v", st)
	}

	want := []byte("pq-mlkem-carries-the-bytes")
	if _, err := cli.PutObject("blobs", "k", want, "application/octet-stream"); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	got, _, _, err := cli.GetObject("blobs", "k")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("GetObject = %q, want %q", got, want)
	}
}

// TestPurePQ_mTLS_MLKEM1024_MLDSA65_AndRejectsP256 proves fail-closed 100%
// Pure-PQ mTLS enforcement on the ZAP object server:
//   - Server refuses nil config, missing ClientCAs, and P-256 certs upfront.
//   - Client with ML-DSA-65 cert + MLKEM1024 succeeds and verifies Pure-PQ state.
//   - Client with P-256 cert, classical P-256/X25519 curve, or no client cert
//     is rejected.
func TestPurePQ_mTLS_MLKEM1024_MLDSA65_AndRejectsP256(t *testing.T) {
	store := newMemStore()
	srvCert, cliCert, pqPool := mintMLDSA65PKI(t, "s3.purepq.hanzo.test", "cloud.purepq.hanzo.test")
	p256Cert, p256Pool := selfSignedTLS(t)

	// 1. Fail-closed server config checks.
	if _, err := ServePurePQ("tcp", "127.0.0.1:0", store, nil); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServePurePQ(nil) = %v, want ErrPurePQRequired", err)
	}
	if _, err := ServePurePQ("tcp", "127.0.0.1:0", store, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServePurePQ(missing ClientCAs) = %v, want ErrPurePQRequired", err)
	}
	if _, err := ServePurePQ("tcp", "127.0.0.1:0", store, &tls.Config{
		Certificates: []tls.Certificate{p256Cert},
		ClientCAs:    p256Pool,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServePurePQ(P-256 cert) = %v, want ErrPurePQRequired", err)
	}

	// 2. Start Pure-PQ mTLS server.
	srv, err := ServePurePQ("tcp", "127.0.0.1:0", store, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pqPool,
	})
	if err != nil {
		t.Fatalf("ServePurePQ: %v", err)
	}
	defer srv.Close()

	// 3. Positive path: Pure-PQ MLKEM1024 + ML-DSA-65 mTLS client succeeds.
	cli, err := DialPurePQ("tcp", srv.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pqPool,
		ServerName:   "s3.purepq.hanzo.test",
	})
	if err != nil {
		t.Fatalf("DialPurePQ: %v", err)
	}
	defer cli.Close()

	if err := cli.VerifyPurePQ(); err != nil {
		t.Fatalf("VerifyPurePQ: %v", err)
	}
	if st := cli.TLSState(); st == nil || st.CurveID != tls.MLKEM1024 || st.Version != tls.VersionTLS13 {
		t.Fatalf("unexpected TLS state: %+v", st)
	}
	if err := cli.Ready(context.Background()); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	want := []byte("pure-pq-mlkem1024-mldsa65-object-payload")
	if _, err := cli.PutObject("blobs", "pq/obj.bin", want, "application/octet-stream"); err != nil {
		t.Fatalf("PutObject over Pure-PQ: %v", err)
	}
	got, _, _, err := cli.GetObject("blobs", "pq/obj.bin")
	if err != nil {
		t.Fatalf("GetObject over Pure-PQ: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("GetObject payload mismatch")
	}

	// 4. Negative: DialPurePQ refuses a P-256 client cert upfront.
	if badCli, err := DialPurePQ("tcp", srv.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{p256Cert},
		RootCAs:      pqPool,
		ServerName:   "s3.purepq.hanzo.test",
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		if badCli != nil {
			_ = badCli.Close()
		}
		t.Fatalf("DialPurePQ(P-256 client cert) = %v, want ErrPurePQRequired", err)
	}

	// 5. Negative: Classical P-256 curve client rejected by Pure-PQ server.
	for _, curve := range []tls.CurveID{tls.CurveP256, tls.X25519, tls.X25519MLKEM768} {
		c, dialErr := tls.Dial("tcp", srv.Addr().String(), &tls.Config{
			Certificates:     []tls.Certificate{cliCert},
			RootCAs:          pqPool,
			ServerName:       "s3.purepq.hanzo.test",
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{curve},
		})
		if dialErr == nil {
			_ = c.SetDeadline(time.Now().Add(500 * time.Millisecond))
			var b [1]byte
			_, dialErr = c.Read(b[:])
			_ = c.Close()
		}
		if dialErr == nil {
			t.Fatalf("Pure-PQ server accepted non-MLKEM1024 curve %v", curve)
		}
	}

	// 6. Negative: Client without client cert (one-way TLS) rejected by mTLS server.
	c, dialErr := tls.Dial("tcp", srv.Addr().String(), &tls.Config{
		RootCAs:          pqPool,
		ServerName:       "s3.purepq.hanzo.test",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})
	if dialErr == nil {
		_ = c.SetDeadline(time.Now().Add(500 * time.Millisecond))
		var b [1]byte
		_, dialErr = c.Read(b[:])
		_ = c.Close()
	}
	if dialErr == nil {
		t.Fatal("Pure-PQ mTLS server accepted client without client certificate")
	}

	// 7. Negative: Raw TLS client presenting a P-256 cert rejected by Pure-PQ server.
	c, dialErr = tls.Dial("tcp", srv.Addr().String(), &tls.Config{
		Certificates:     []tls.Certificate{p256Cert},
		RootCAs:          pqPool,
		ServerName:       "s3.purepq.hanzo.test",
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
	})
	if dialErr == nil {
		_ = c.SetDeadline(time.Now().Add(500 * time.Millisecond))
		var b [1]byte
		_, dialErr = c.Read(b[:])
		_ = c.Close()
	}
	if dialErr == nil {
		t.Fatal("Pure-PQ mTLS server accepted P-256 client certificate")
	}
}

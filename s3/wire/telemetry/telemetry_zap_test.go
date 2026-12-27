// Copyright (C) 2026, Hanzo AI, Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package telemetrywire

import (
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
	"strings"
	"sync"
	"testing"
	"time"

	"zap-proto.io/go/transport"
)

type fakeCollector struct {
	mu  sync.Mutex
	got CollectRequestInput
	err error
}

func (f *fakeCollector) Collect(req CollectRequest) (CollectResponseInput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return CollectResponseInput{}, f.err
	}
	f.got = CollectRequestInput{
		TopologyId:        req.TopologyId(),
		Version:           req.Version(),
		Os:                req.Os(),
		VolumeServerCount: req.VolumeServerCount(),
		TotalDiskBytes:    req.TotalDiskBytes(),
		TotalVolumeCount:  req.TotalVolumeCount(),
		FilerCount:        req.FilerCount(),
		BrokerCount:       req.BrokerCount(),
		Timestamp:         req.Timestamp(),
	}
	return CollectResponseInput{
		Success: true,
		Message: "Telemetry data received",
	}, nil
}

func mintMLDSA65Pair(t *testing.T) (srvCfg, cliCfg *tls.Config) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "telemetry-test-ca"},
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
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	mintLeaf := func(serial int64, cn string) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
	}

	srvCfg = transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{mintLeaf(2, "telemetry-server")},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	cliCfg = transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{mintLeaf(3, "telemetry-client")},
		RootCAs:      pool,
		ServerName:   "localhost",
	})
	return srvCfg, cliCfg
}

func TestCollectPurePQRoundTrip(t *testing.T) {
	srvCfg, cliCfg := mintMLDSA65Pair(t)
	fc := &fakeCollector{}

	srv, err := ServePurePQ("tcp", "127.0.0.1:0", fc, srvCfg)
	if err != nil {
		t.Fatalf("ServePurePQ: %v", err)
	}
	defer srv.Close()

	cli, err := DialPurePQ("tcp", srv.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("DialPurePQ: %v", err)
	}
	defer cli.Close()

	want := CollectRequestInput{
		TopologyId:        "topo-pq-1",
		Version:           "4.34",
		Os:                "linux/arm64",
		VolumeServerCount: 6,
		TotalDiskBytes:    1 << 40,
		TotalVolumeCount:  128,
		FilerCount:        3,
		BrokerCount:       2,
		Timestamp:         1766830000,
	}

	resp, err := cli.Collect(want)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if !resp.Success || resp.Message != "Telemetry data received" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	fc.mu.Lock()
	got := fc.got
	fc.mu.Unlock()
	if got != want {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", got, want)
	}
}

func TestCollectPurePQServerErrorPropagates(t *testing.T) {
	srvCfg, cliCfg := mintMLDSA65Pair(t)
	fc := &fakeCollector{err: errors.New("missing required fields")}

	srv, err := ServePurePQ("tcp", "127.0.0.1:0", fc, srvCfg)
	if err != nil {
		t.Fatalf("ServePurePQ: %v", err)
	}
	defer srv.Close()

	cli, err := DialPurePQ("tcp", srv.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("DialPurePQ: %v", err)
	}
	defer cli.Close()

	_, err = cli.Collect(CollectRequestInput{})
	if err == nil || !strings.Contains(err.Error(), "missing required fields") {
		t.Fatalf("Collect err = %v, want substring 'missing required fields'", err)
	}
}

func TestServeAndDialPurePQ_FailClosed(t *testing.T) {
	fc := &fakeCollector{}
	if _, err := ServePurePQ("tcp", "127.0.0.1:0", fc, nil); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServePurePQ(nil) = %v, want ErrPurePQRequired", err)
	}
	if _, err := DialPurePQ("tcp", "127.0.0.1:1", nil); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("DialPurePQ(nil) = %v, want ErrPurePQRequired", err)
	}

	// Classical ECDSA P-256 cert must be refused fail-closed.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "classical"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, ecKey.Public(), ecKey)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	classical := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: ecKey}},
	}
	if _, err := ServePurePQ("tcp", "127.0.0.1:0", fc, classical); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServePurePQ(P-256) = %v, want ErrPurePQRequired", err)
	}
	if _, err := DialPurePQ("tcp", "127.0.0.1:1", classical); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("DialPurePQ(P-256) = %v, want ErrPurePQRequired", err)
	}
}

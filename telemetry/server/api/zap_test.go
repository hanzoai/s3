package api

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	telemetrywire "hanzo.ai/s3/s3/wire/telemetry"
	"hanzo.ai/s3/telemetry/server/storage"
	"zap-proto.io/go/transport"
)

func mintServerTestPQPair(t *testing.T) (srvCfg, cliCfg *tls.Config) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "telemetry-api-ca"},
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
		Certificates: []tls.Certificate{mintLeaf(2, "telemetry-api-srv")},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	cliCfg = transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{mintLeaf(3, "telemetry-api-cli")},
		RootCAs:      pool,
		ServerName:   "localhost",
	})
	return srvCfg, cliCfg
}

func TestHandler_ServeZAPPurePQ(t *testing.T) {
	srvCfg, cliCfg := mintServerTestPQPair(t)
	store := storage.NewPrometheusStorage()
	h := NewHandler(store)

	srv, err := ServeZAPPurePQ("127.0.0.1:0", h, srvCfg)
	if err != nil {
		t.Fatalf("ServeZAPPurePQ: %v", err)
	}
	defer srv.Close()

	cli, err := telemetrywire.DialPurePQ("tcp", srv.Addr().String(), cliCfg)
	if err != nil {
		t.Fatalf("DialPurePQ: %v", err)
	}
	defer cli.Close()

	resp, err := cli.Collect(telemetrywire.CollectRequestInput{
		TopologyId:        "topo-server-pq",
		Version:           "4.34",
		Os:                "linux/arm64",
		VolumeServerCount: 3,
		TotalDiskBytes:    4096,
		TotalVolumeCount:  12,
		FilerCount:        2,
		BrokerCount:       1,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if !resp.Success {
		t.Fatalf("expected Success=true, got %+v", resp)
	}

	instances, err := store.GetInstances(10)
	if err != nil {
		t.Fatalf("GetInstances: %v", err)
	}
	if len(instances) != 1 {
		t.Fatalf("got %d stored instances, want 1", len(instances))
	}

	// Missing required fields must return an error over ZAP.
	_, err = cli.Collect(telemetrywire.CollectRequestInput{TopologyId: "only-id"})
	if err == nil || !strings.Contains(err.Error(), "missing required fields") {
		t.Fatalf("expected missing required fields error, got %v", err)
	}
}

func TestServeZAPPurePQ_FailClosed(t *testing.T) {
	if _, err := ServeZAPPurePQ("127.0.0.1:0", NewHandler(nil), nil); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ServeZAPPurePQ(nil) = %v, want ErrPurePQRequired", err)
	}
	if _, err := LoadPurePQServerTLSConfig("/nonexistent/tls.crt", "/nonexistent/tls.key", "/nonexistent/ca.crt"); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("LoadPurePQServerTLSConfig(missing) = %v, want ErrPurePQRequired", err)
	}
}

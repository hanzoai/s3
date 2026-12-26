package pb

import (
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

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/filerstub"
	filersvc "hanzo.ai/s3/s3/svc/filer"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"zap-proto.io/go/transport"
)

type stubPingFiler struct {
	filerstub.FilerServer
	sig int32
}

func (s *stubPingFiler) GetFilerConfiguration(_ context.Context, _ *filer_pb.GetFilerConfigurationRequest) (*filer_pb.GetFilerConfigurationResponse, error) {
	return &filer_pb.GetFilerConfigurationResponse{Signature: s.sig}, nil
}

func mintIsolatedMLDSA65Pair(t *testing.T, cn string) (serverCfg, clientCfg *tls.Config) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn + "-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	mintLeaf := func(serial int64, leafCN string) tls.Certificate {
		k, kerr := mldsa.GenerateKey(mldsa.MLDSA65())
		if kerr != nil {
			t.Fatalf("mldsa.GenerateKey(leaf): %v", kerr)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: leafCN},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, cerr := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if cerr != nil {
			t.Fatalf("create leaf cert: %v", cerr)
		}
		return tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  k,
		}
	}

	serverCfg = pureServiceConfig(&tls.Config{
		Certificates: []tls.Certificate{mintLeaf(2, cn+"-server")},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	clientCfg = pureServiceConfig(&tls.Config{
		Certificates: []tls.Certificate{mintLeaf(3, cn+"-client")},
		RootCAs:      pool,
	})
	return serverCfg, clientCfg
}

func TestDialZapWithTLS_FailClosedOnInvalidConfigs(t *testing.T) {
	if _, err := DialZapWithTLS("127.0.0.1:1", nil); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("DialZapWithTLS(nil) = %v, want ErrPurePQRequired", err)
	}
	if _, err := DialZapWithTLS("127.0.0.1:1", &tls.Config{}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("DialZapWithTLS(empty) = %v, want ErrPurePQRequired", err)
	}

	// Non-PQ P-256 cert must be rejected fail-closed before dialing.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(9),
		Subject:      pkix.Name{CommonName: "classical-leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, ecKey.Public(), ecKey)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	if _, err := DialZapWithTLS("127.0.0.1:1", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: ecKey}},
		RootCAs:      pool,
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("DialZapWithTLS(P-256) = %v, want ErrPurePQRequired", err)
	}
}

// TestWithGrpcFilerClient_HonorsPerClusterDialOptionTLS proves cross-cluster
// callers such as filer.sync (-a.security / -b.security) route over distinct
// Pure-PQ mTLS 1.3 trust roots and cannot cross-authenticate against the wrong
// cluster's CA.
func TestWithGrpcFilerClient_HonorsPerClusterDialOptionTLS(t *testing.T) {
	srvACfg, cliACfg := mintIsolatedMLDSA65Pair(t, "cluster-a")
	srvBCfg, cliBCfg := mintIsolatedMLDSA65Pair(t, "cluster-b")

	srvA, err := transport.ListenStreamPurePQ("tcp", "127.0.0.1:0", srvACfg,
		filerwire.Dispatch(filersvc.NewServerBackend(&stubPingFiler{sig: 101})), nil)
	if err != nil {
		t.Fatalf("listen cluster A: %v", err)
	}
	defer srvA.Close()

	srvB, err := transport.ListenStreamPurePQ("tcp", "127.0.0.1:0", srvBCfg,
		filerwire.Dispatch(filersvc.NewServerBackend(&stubPingFiler{sig: 202})), nil)
	if err != nil {
		t.Fatalf("listen cluster B: %v", err)
	}
	defer srvB.Close()

	addrA := NewServerAddressWithGrpcPort("127.0.0.1:1", srvA.Addr().(*net.TCPAddr).Port)
	addrB := NewServerAddressWithGrpcPort("127.0.0.1:1", srvB.Addr().(*net.TCPAddr).Port)

	optA := DialOption{TLS: cliACfg}
	optB := DialOption{TLS: cliBCfg}

	var gotA, gotB int32
	if err := WithGrpcFilerClient(false, 0, addrA, optA, func(c filer_pb.HanzoFilerClient) error {
		resp, err := c.GetFilerConfiguration(context.Background(), &filer_pb.GetFilerConfigurationRequest{})
		if err != nil {
			return err
		}
		gotA = resp.Signature
		return nil
	}); err != nil {
		t.Fatalf("cluster A call with optA failed: %v", err)
	}
	if gotA != 101 {
		t.Fatalf("cluster A signature = %d, want 101", gotA)
	}

	if err := WithGrpcFilerClient(false, 0, addrB, optB, func(c filer_pb.HanzoFilerClient) error {
		resp, err := c.GetFilerConfiguration(context.Background(), &filer_pb.GetFilerConfigurationRequest{})
		if err != nil {
			return err
		}
		gotB = resp.Signature
		return nil
	}); err != nil {
		t.Fatalf("cluster B call with optB failed: %v", err)
	}
	if gotB != 202 {
		t.Fatalf("cluster B signature = %d, want 202", gotB)
	}

	// Cross-cluster dial (cluster A cert against cluster B server) must fail closed.
	if err := WithGrpcFilerClient(false, 0, addrB, optA, func(c filer_pb.HanzoFilerClient) error {
		_, err := c.GetFilerConfiguration(context.Background(), &filer_pb.GetFilerConfigurationRequest{})
		return err
	}); err == nil {
		t.Fatalf("expected cluster A Pure-PQ DialOption to fail against cluster B CA, but succeeded")
	}
}

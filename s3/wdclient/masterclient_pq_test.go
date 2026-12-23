package wdclient

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/svc/master"
	"hanzo.ai/s3/s3/util"
	masterwire "hanzo.ai/s3/s3/wire/master"
)

func stagePurePQPKIForWdclient(t *testing.T) {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-wdclient-test-ca"},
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
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(leaf): %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: pb.DefaultPQTLSServerName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{pb.DefaultPQTLSServerName, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatalf("write tls.crt: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write tls.key: %v", err)
	}

	v := util.GetViper()
	prev := map[string]string{
		"grpc.ca":          v.GetString("grpc.ca"),
		"grpc.server_name": v.GetString("grpc.server_name"),
		"grpc.master.cert": v.GetString("grpc.master.cert"),
		"grpc.master.key":  v.GetString("grpc.master.key"),
	}
	v.Set("grpc.ca", caPath)
	v.Set("grpc.server_name", pb.DefaultPQTLSServerName)
	v.Set("grpc.master.cert", certPath)
	v.Set("grpc.master.key", keyPath)
	t.Cleanup(func() {
		for k, val := range prev {
			v.Set(k, val)
		}
	})
}

type pingOnlyMaster struct {
	master_pb.UnimplementedHanzoServer
	startNs int64
}

func (p *pingOnlyMaster) Ping(_ context.Context, _ *master_pb.PingRequest) (*master_pb.PingResponse, error) {
	return &master_pb.PingResponse{StartTimeNs: p.startNs, StopTimeNs: p.startNs + 1}, nil
}

// TestMasterClient_WithZapClient_PurePQ verifies WithZapClient dials the master
// over Pure-PQ mTLS 1.3 (pb.DialMasterZapAddr) and fails closed when certs are
// missing (zero plaintext fallback).
func TestMasterClient_WithZapClient_PurePQ(t *testing.T) {
	stagePurePQPKIForWdclient(t)

	const wantTs = int64(1735000000123456789)
	dispatch := masterwire.Dispatch(master.NewServerBackend(&pingOnlyMaster{startNs: wantTs}))
	srv, pqTLS, err := pb.ListenStreamZap("127.0.0.1:0", "grpc.master", dispatch, nil)
	if err != nil {
		t.Fatalf("ListenStreamZap: %v", err)
	}
	if !pqTLS {
		t.Fatal("expected Pure-PQ mTLS 1.3 master ZAP listener")
	}
	t.Cleanup(func() { _ = srv.Close() })

	zapPort := srv.Addr().(*net.TCPAddr).Port
	grpcPort := pb.GrpcPortFromZapPort(zapPort)
	masterAddr := pb.ServerAddress(fmt.Sprintf("127.0.0.1:0.%d", grpcPort))

	mc := NewMasterClient(pb.DialOption{}, "", cluster.MasterType, "", "", "", pb.ServerDiscovery{})
	mc.setCurrentMaster(masterAddr)

	var gotTs int64
	if err := mc.WithZapClient(func(client *masterwire.Client) error {
		resp, err := client.Ping(context.Background(), masterwire.PingRequestInput{})
		if err != nil {
			return err
		}
		gotTs = resp.StartTimeNs()
		return nil
	}); err != nil {
		t.Fatalf("WithZapClient over Pure-PQ: %v", err)
	}
	if gotTs != wantTs {
		t.Fatalf("Ping StartTimeNs = %d, want %d", gotTs, wantTs)
	}

	// Clear certs and verify WithZapClient fails closed with ErrPurePQRequired.
	v := util.GetViper()
	v.Set("grpc.ca", "")
	v.Set("grpc.master.cert", "")
	v.Set("grpc.master.key", "")
	if err := mc.WithZapClient(func(client *masterwire.Client) error {
		return nil
	}); !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("WithZapClient without Pure-PQ certs = %v, want ErrPurePQRequired", err)
	}
}

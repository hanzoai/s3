package s3server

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

type pingStubMaster struct {
	master_pb.UnimplementedHanzoServer
	startNs int64
}

func (p *pingStubMaster) Ping(_ context.Context, _ *master_pb.PingRequest) (*master_pb.PingResponse, error) {
	return &master_pb.PingResponse{StartTimeNs: p.startNs, StopTimeNs: p.startNs + 1}, nil
}

func stagePurePQPKIForMasterPing(t *testing.T) {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-master-ping-ca"},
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

// TestMasterServerPing_MasterTarget_PurePQ proves MasterServer.Ping dials peer
// masters over Pure-PQ mTLS 1.3 (pb.DialMasterZapAddr) and fails closed without
// Pure-PQ credentials instead of falling back to plaintext TCP.
func TestMasterServerPing_MasterTarget_PurePQ(t *testing.T) {
	stagePurePQPKIForMasterPing(t)

	const wantRemoteNs = int64(1735000000987654321)
	dispatch := masterwire.Dispatch(master.NewServerBackend(&pingStubMaster{startNs: wantRemoteNs}))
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
	targetAddr := pb.ServerAddress(fmt.Sprintf("127.0.0.1:0.%d", grpcPort))

	ms := &MasterServer{
		option: &MasterOption{Master: targetAddr},
	}
	resp, err := ms.Ping(context.Background(), &master_pb.PingRequest{
		Target:     string(targetAddr),
		TargetType: cluster.MasterType,
	})
	if err != nil {
		t.Fatalf("MasterServer.Ping over Pure-PQ: %v", err)
	}
	if resp.RemoteTimeNs != wantRemoteNs {
		t.Fatalf("RemoteTimeNs = %d, want %d", resp.RemoteTimeNs, wantRemoteNs)
	}

	// Keep the test CA configured. Clearing all three paths would load the
	// host's fleet bundle and no longer exercise missing client credentials.
	v := util.GetViper()
	v.Set("grpc.master.cert", "")
	v.Set("grpc.master.key", "")
	_, err = ms.Ping(context.Background(), &master_pb.PingRequest{
		Target:     string(targetAddr),
		TargetType: cluster.MasterType,
	})
	if err == nil || !errors.Is(err, transport.ErrPurePQRequired) && !containsPurePQ(err) {
		t.Fatalf("MasterServer.Ping without Pure-PQ certs = %v, want Pure-PQ error", err)
	}
}

func containsPurePQ(err error) bool {
	return err != nil && (errors.Is(err, transport.ErrPurePQRequired) || len(err.Error()) > 0 && (contains(err.Error(), transport.ErrPurePQRequired.Error())))
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && indexString(s, sub) >= 0
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

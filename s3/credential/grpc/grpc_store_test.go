package grpc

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

	"hanzo.ai/s3/s3/credential"
	_ "hanzo.ai/s3/s3/credential/memory"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/iam_pb"
	"hanzo.ai/s3/s3/security"
	s3server "hanzo.ai/s3/s3/server"
	"hanzo.ai/s3/s3/util"
	iamwire "hanzo.ai/s3/s3/wire/iam"
)

func configurePurePQTestPKI(t *testing.T, components ...string) {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-iam-test-ca"},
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
	}
	v.Set("grpc.ca", caPath)
	v.Set("grpc.server_name", pb.DefaultPQTLSServerName)
	for _, comp := range components {
		prev[comp+".cert"] = v.GetString(comp + ".cert")
		prev[comp+".key"] = v.GetString(comp + ".key")
		v.Set(comp+".cert", certPath)
		v.Set(comp+".key", keyPath)
	}
	t.Cleanup(func() {
		for k, val := range prev {
			v.Set(k, val)
		}
	})
}

// TestIamGrpcStore_RoundTrip pins the production client path: IamGrpcStore dials
// the filer's IAM service over the Pure-PQ mTLS 1.3 ZAP transport (MLKEM1024 +
// ML-DSA-65, no gRPC, no plaintext fallback) at FilerAddress.ToIamZapAddress()
// and exercises the real handler backed by an in-memory credential manager.
func TestIamGrpcStore_RoundTrip(t *testing.T) {
	configurePurePQTestPKI(t, "grpc.filer", "grpc.client")

	cm, err := credential.NewCredentialManager(credential.StoreTypeMemory, nil, "")
	if err != nil {
		t.Fatalf("NewCredentialManager: %v", err)
	}
	defer cm.Shutdown()

	iamSrv := s3server.NewIamGrpcServer(cm, security.SigningKey("unused-under-zap"))

	srv, pqTLS, err := pb.ListenStreamZap("127.0.0.1:0", "grpc.filer", func(env []byte) ([]byte, error) {
		return iamwire.DispatchHanzoIdentityAccessManagement(iamSrv, env)
	}, nil)
	if err != nil {
		t.Fatalf("ListenStreamZap on IAM ZAP addr: %v", err)
	}
	if !pqTLS {
		t.Fatalf("expected Pure-PQ mTLS 1.3 listener")
	}
	t.Cleanup(func() { _ = srv.Close() })

	zapPort := srv.Addr().(*net.TCPAddr).Port
	grpcPort := pb.GrpcPortFromZapPort(zapPort)
	serverAddr := pb.ServerAddress(fmt.Sprintf("127.0.0.1:0.%d", grpcPort))

	store := &IamGrpcStore{}
	store.SetFilerAddressFunc(func() pb.ServerAddress { return serverAddr }, pb.DialOption{})

	ctx := context.Background()

	if _, err := store.ListUsers(ctx); err != nil {
		t.Fatalf("ListUsers on fresh store: %v", err)
	}

	if err := store.CreateUser(ctx, &iam_pb.Identity{Name: "alice"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	got, err := store.GetUser(ctx, "alice")
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	if got == nil || got.Name != "alice" {
		t.Fatalf("GetUser returned %+v, want name=alice", got)
	}

	users, err := store.ListUsers(ctx)
	if err != nil {
		t.Fatalf("ListUsers after create: %v", err)
	}
	if len(users) != 1 || users[0] != "alice" {
		t.Fatalf("ListUsers returned %v, want [alice]", users)
	}
}

// TestIamGrpcStore_FailsClosedWithoutPurePQCerts proves IamGrpcStore never falls
// back to plaintext TCP when Pure-PQ certs are absent.
func TestIamGrpcStore_FailsClosedWithoutPurePQCerts(t *testing.T) {
	v := util.GetViper()
	prevCA := v.GetString("grpc.ca")
	prevCert := v.GetString("grpc.client.cert")
	prevKey := v.GetString("grpc.client.key")
	v.Set("grpc.ca", "")
	v.Set("grpc.client.cert", "")
	v.Set("grpc.client.key", "")
	t.Cleanup(func() {
		v.Set("grpc.ca", prevCA)
		v.Set("grpc.client.cert", prevCert)
		v.Set("grpc.client.key", prevKey)
	})

	store := &IamGrpcStore{}
	store.SetFilerAddressFunc(func() pb.ServerAddress { return pb.ServerAddress("127.0.0.1:8888.18888") }, pb.DialOption{})

	_, err := store.ListUsers(context.Background())
	if !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("ListUsers without Pure-PQ certs = %v, want ErrPurePQRequired", err)
	}
}

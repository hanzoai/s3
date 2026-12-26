package shell

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/filerstub"
	"hanzo.ai/s3/s3/svc/filer"
	"hanzo.ai/s3/s3/util"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
)

type fsMvTestFilerServer struct {
	filerstub.FilerServer

	lookupReq *filer_pb.LookupDirectoryEntryRequest
	renameReq *filer_pb.AtomicRenameEntryRequest
}

func (s *fsMvTestFilerServer) LookupDirectoryEntry(_ context.Context, req *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	s.lookupReq = req
	if req.Directory == "/dst" && req.Name == "dir" {
		return &filer_pb.LookupDirectoryEntryResponse{
			Entry: &filer_pb.Entry{
				Name:        "dir",
				IsDirectory: true,
				Attributes:  &filer_pb.FuseAttributes{},
			},
		}, nil
	}
	return nil, fmt.Errorf("NotFound: not found")
}

func (s *fsMvTestFilerServer) AtomicRenameEntry(_ context.Context, req *filer_pb.AtomicRenameEntryRequest) (*filer_pb.AtomicRenameEntryResponse, error) {
	s.renameReq = req
	return &filer_pb.AtomicRenameEntryResponse{}, nil
}

func TestFsMvMovesIntoExistingDestinationDirectory(t *testing.T) {
	filerServer := &fsMvTestFilerServer{}
	commandEnv, cleanup := newFsMvTestCommandEnv(t, filerServer)
	defer cleanup()

	var output bytes.Buffer
	err := (&commandFsMv{}).Do([]string{"/src/file", "/dst/dir"}, commandEnv, &output)
	if err != nil {
		t.Fatalf("fs.mv returned error: %v", err)
	}

	if filerServer.lookupReq == nil {
		t.Fatal("expected fs.mv to look up destination entry")
	}
	if filerServer.lookupReq.Directory != "/dst" || filerServer.lookupReq.Name != "dir" {
		t.Fatalf("destination lookup = directory %q name %q, want /dst dir", filerServer.lookupReq.Directory, filerServer.lookupReq.Name)
	}
	if filerServer.renameReq == nil {
		t.Fatal("expected fs.mv to issue rename")
	}
	if filerServer.renameReq.NewDirectory != "/dst/dir" || filerServer.renameReq.NewName != "file" {
		t.Fatalf("rename target = directory %q name %q, want /dst/dir file", filerServer.renameReq.NewDirectory, filerServer.renameReq.NewName)
	}
}

func newFsMvTestCommandEnv(t *testing.T, filerServer filer_pb.HanzoFilerServer) (*CommandEnv, func()) {
	t.Helper()

	dir := t.TempDir()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "shell-test-pure-pq-ca"},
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
		Subject:      pkix.Name{CommonName: "shell-test-filer"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafKeyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatalf("write tls.crt: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafKeyDER}), 0o600); err != nil {
		t.Fatalf("write tls.key: %v", err)
	}

	v := util.GetViper()
	prevCA, prevCert, prevKey, prevSN := v.GetString("grpc.ca"), v.GetString("grpc.filer.cert"), v.GetString("grpc.filer.key"), v.GetString("grpc.server_name")
	v.Set("grpc.ca", caPath)
	v.Set("grpc.filer.cert", certPath)
	v.Set("grpc.filer.key", keyPath)
	v.Set("grpc.server_name", "")
	t.Cleanup(func() {
		v.Set("grpc.ca", prevCA)
		v.Set("grpc.filer.cert", prevCert)
		v.Set("grpc.filer.key", prevKey)
		v.Set("grpc.server_name", prevSN)
	})

	// Serve the fake filer over strict Pure-PQ mTLS 1.3 ZAP so fs.mv exercises
	// the real production Pure-PQ ZAP client+server path.
	srv, _, err := pb.ListenStreamZap("127.0.0.1:0", "grpc.filer",
		filerwire.Dispatch(filer.NewServerBackend(filerServer)),
		filerstream.Handler(filer.NewStreamServer(filerServer)))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	grpcPort := srv.Addr().(*net.TCPAddr).Port

	cleanup := func() {
		_ = srv.Close()
	}

	return &CommandEnv{
		option: &ShellOptions{
			FilerAddress:   pb.ServerAddress(fmt.Sprintf("127.0.0.1:0.%d", grpcPort)),
			GrpcDialOption: pb.DialOption{},
			Directory:      "/",
		},
	}, cleanup
}

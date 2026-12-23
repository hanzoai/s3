package credential_test

import (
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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/credential"
	"hanzo.ai/s3/s3/credential/memory"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/iam_pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/svc/master"
	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/wdclient"
	iamwire "hanzo.ai/s3/s3/wire/iam"
	"hanzo.ai/s3/s3/wire/iamadapt"
	masterwire "hanzo.ai/s3/s3/wire/master"
	"hanzo.ai/s3/s3/wire/master/masterstream"
	s3wire "hanzo.ai/s3/s3/wire/s3"
)

func stagePurePQPKIForCredTests(t *testing.T, components ...string) {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-cred-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPath := filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	require.NoError(t, err)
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
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	require.NoError(t, err)
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))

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

type fakeS3CacheServer struct {
	mu      sync.Mutex
	put     []string
	removed []string
}

func (f *fakeS3CacheServer) PutIdentity(req []byte) ([]byte, error) {
	msg, err := iamwire.WrapPutIdentityRequest(req)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.put = append(f.put, msg.Identity().Name())
	return iamwire.NewPutIdentityResponse(iamwire.PutIdentityResponseInput{}), nil
}

func (f *fakeS3CacheServer) RemoveIdentity(req []byte) ([]byte, error) {
	msg, err := iamwire.WrapRemoveIdentityRequest(req)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, msg.Username())
	return iamwire.NewRemoveIdentityResponse(iamwire.RemoveIdentityResponseInput{}), nil
}

func (f *fakeS3CacheServer) PutPolicy(_ []byte) ([]byte, error)     { return nil, nil }
func (f *fakeS3CacheServer) GetPolicy(_ []byte) ([]byte, error)     { return nil, nil }
func (f *fakeS3CacheServer) ListPolicies(_ []byte) ([]byte, error)  { return nil, nil }
func (f *fakeS3CacheServer) DeletePolicy(_ []byte) ([]byte, error)  { return nil, nil }
func (f *fakeS3CacheServer) PutGroup(_ []byte) ([]byte, error)      { return nil, nil }
func (f *fakeS3CacheServer) RemoveGroup(_ []byte) ([]byte, error)   { return nil, nil }

type stubMasterForCache struct {
	master_pb.UnimplementedHanzoServer
	s3Addr string
}

func (s *stubMasterForCache) ListClusterNodes(_ context.Context, _ *master_pb.ListClusterNodesRequest) (*master_pb.ListClusterNodesResponse, error) {
	return &master_pb.ListClusterNodesResponse{
		ClusterNodes: []*master_pb.ListClusterNodesResponse_ClusterNode{{Address: s.s3Addr}},
	}, nil
}

func (s *stubMasterForCache) KeepConnected(stream master_pb.Hanzo_KeepConnectedServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&master_pb.KeepConnectedResponse{}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return nil
}

// TestPropagatingStore_PurePQTLSFanout verifies PropagatingCredentialStore dials
// the S3 IAM cache listener over Pure-PQ mTLS 1.3 (pb.DialZap(..., "grpc.client"))
// and delivers PutIdentity / RemoveIdentity, while refusing plaintext listeners.
func TestPropagatingStore_PurePQTLSFanout(t *testing.T) {
	stagePurePQPKIForCredTests(t, "grpc.master", "grpc.s3", "grpc.client")

	// Start a Pure-PQ mTLS 1.3 HanzoS3IamCache ZAP listener.
	fakeCache := &fakeS3CacheServer{}
	var (
		cacheSrv *transport.Server
		s3HTTP   string
	)
	for base := 22000; base < 23000; base++ {
		httpAddr := fmt.Sprintf("127.0.0.1:%d", base)
		cacheAddr := iamadapt.CacheZapAddress(pb.ServerToGrpcAddress(httpAddr))
		srv, pqTLS, err := pb.ListenStreamZap(cacheAddr, "grpc.s3", func(env []byte) ([]byte, error) {
			return s3wire.DispatchHanzoS3IamCache(fakeCache, env)
		}, nil)
		if err == nil {
			require.True(t, pqTLS)
			cacheSrv = srv
			s3HTTP = httpAddr
			break
		}
	}
	require.NotNil(t, cacheSrv, "could not bind Pure-PQ S3 IAM cache listener")
	t.Cleanup(func() { _ = cacheSrv.Close() })

	// Start a Pure-PQ mTLS 1.3 master ZAP server so MasterClient connects end-to-end.
	stub := &stubMasterForCache{s3Addr: s3HTTP}
	masterSrv, pqTLS, err := pb.ListenStreamZap(
		"127.0.0.1:0",
		"grpc.master",
		masterwire.Dispatch(master.NewServerBackend(stub)),
		masterstream.Handler(master.NewStreamServer(stub)),
	)
	require.NoError(t, err)
	require.True(t, pqTLS)
	t.Cleanup(func() { _ = masterSrv.Close() })

	masterZapPort := masterSrv.Addr().(*net.TCPAddr).Port
	masterGrpcPort := pb.GrpcPortFromZapPort(masterZapPort)
	masterAddr := pb.ServerAddress(fmt.Sprintf("127.0.0.1:0.%d", masterGrpcPort))

	sd := pb.NewServiceDiscoveryFromMap(map[string]pb.ServerAddress{"m1": masterAddr})
	mc := wdclient.NewMasterClient(pb.DialOption{}, "", cluster.FilerType, "", "", "", *sd)
	connCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go mc.KeepConnectedToMaster(connCtx)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	mc.WaitUntilConnected(waitCtx)
	require.NoError(t, waitCtx.Err())

	upstream := &memory.MemoryStore{}
	require.NoError(t, upstream.Initialize(nil, ""))
	ps := credential.NewPropagatingCredentialStore(upstream, mc, pb.DialOption{})

	ctx := context.Background()
	require.NoError(t, ps.CreateUser(ctx, &iam_pb.Identity{Name: "pq-alice"}))
	require.NoError(t, ps.DeleteUser(ctx, "pq-alice"))

	fakeCache.mu.Lock()
	defer fakeCache.mu.Unlock()
	require.Equal(t, []string{"pq-alice"}, fakeCache.put)
	require.Equal(t, []string{"pq-alice"}, fakeCache.removed)

	// Negative check: verify a plaintext TCP listener is rejected by pb.DialZap("grpc.client").
	plainLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	plainSrv := transport.Serve(plainLn, func(env []byte) ([]byte, error) {
		return s3wire.DispatchHanzoS3IamCache(fakeCache, env)
	})
	t.Cleanup(func() { _ = plainSrv.Close() })

	if badConn, dialErr := pb.DialZap(plainLn.Addr().String(), "grpc.client"); dialErr == nil {
		_ = badConn.Close()
		t.Fatal("expected pb.DialZap to reject plaintext IAM cache server")
	}
}

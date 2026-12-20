package filer

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/filerstub"
	"hanzo.ai/s3/s3/pb/master_pb"
	svcf "hanzo.ai/s3/s3/svc/filer"
	"hanzo.ai/s3/s3/util"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
	"zap-proto.io/go/transport"
)

func installMetaAggPurePQTestPKI(t *testing.T) *tls.Config {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "meta-agg-test-ca"},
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
		Subject:      pkix.Name{CommonName: "filer.hanzo.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost", "filer.hanzo.test"},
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
	certPath := filepath.Join(dir, "leaf.crt")
	keyPath := filepath.Join(dir, "leaf.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatalf("write leaf.crt: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write leaf.key: %v", err)
	}

	v := util.GetViper()
	prevCA := v.GetString("grpc.ca")
	prevCert := v.GetString("grpc.filer.cert")
	prevKey := v.GetString("grpc.filer.key")
	prevAllowed := v.GetString("grpc.filer.allowed_commonNames")
	t.Cleanup(func() {
		v.Set("grpc.ca", prevCA)
		v.Set("grpc.filer.cert", prevCert)
		v.Set("grpc.filer.key", prevKey)
		v.Set("grpc.filer.allowed_commonNames", prevAllowed)
	})
	v.Set("grpc.ca", caPath)
	v.Set("grpc.filer.cert", certPath)
	v.Set("grpc.filer.key", keyPath)
	v.Set("grpc.filer.allowed_commonNames", "")

	srvTLS, err := pb.MustPQServerTLSConfig(v, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig: %v", err)
	}
	return srvTLS
}

// TestMetaAggregator_ReconcilePeersIdempotentAndEquals verifies that
// ReconcilePeers attaches missing peers without disrupting already-active
// subscriptions, skips self across port-form aliases, and deduplicates
// host:8888 vs host:8888.18888 via ServerAddress.Equals.
func TestMetaAggregator_ReconcilePeersIdempotentAndEquals(t *testing.T) {
	f := &Filer{
		Signature:     101,
		UniqueFilerId: 101,
	}
	ma := NewMetaAggregator(f, pb.ServerAddress("127.0.0.1:8880.18880"), pb.DialOption{})
	t.Cleanup(ma.Shutdown)

	// Pre-register self and an existing peer subscription under shorthand form.
	selfStop := make(chan struct{})
	existingStop := make(chan struct{})
	ma.peerChansLock.Lock()
	ma.peerChans[pb.ServerAddress("127.0.0.1:8880.18880")] = selfStop
	ma.peerChans[pb.ServerAddress("127.0.0.1:8881")] = existingStop
	ma.peerChansLock.Unlock()

	// Reconcile with self (shorthand), existing peer (explicit grpc port), one missing peer,
	// and one removal (IsAdd: false).
	ma.ReconcilePeers([]*master_pb.ClusterNodeUpdate{
		{Address: "127.0.0.1:8880", IsAdd: true},        // matches self via Equals -> must not disrupt
		{Address: "127.0.0.1:8881.18881", IsAdd: true},  // already subscribed -> must NOT cancel existingStop
		{Address: "127.0.0.1:8882.18882", IsAdd: true},  // missing -> must be attached
		{Address: "127.0.0.1:8883.18883", IsAdd: false}, // removal -> must NOT be attached
	}, time.Now())

	select {
	case <-selfStop:
		t.Fatal("ReconcilePeers cancelled self subscription")
	case <-existingStop:
		t.Fatal("ReconcilePeers cancelled an already-active peer subscription")
	default:
	}

	ma.peerChansLock.Lock()
	defer ma.peerChansLock.Unlock()
	if _, hasRemoved := ma.peerChans[pb.ServerAddress("127.0.0.1:8883.18883")]; hasRemoved {
		t.Fatal("ReconcilePeers attached an IsAdd=false peer")
	}
	if _, hasMissing := ma.peerChans[pb.ServerAddress("127.0.0.1:8882.18882")]; !hasMissing {
		t.Fatal("ReconcilePeers did not attach missing peer 127.0.0.1:8882.18882")
	}
	if len(ma.peerChans) != 3 {
		t.Fatalf("peerChans len = %d, want 3 (%v)", len(ma.peerChans), ma.peerChans)
	}
}

type offsetPersistFakePeer struct {
	filerstub.FilerServer
	sig   int32
	evtTs int64
}

func (p *offsetPersistFakePeer) GetFilerConfiguration(_ context.Context, _ *filer_pb.GetFilerConfigurationRequest) (*filer_pb.GetFilerConfigurationResponse, error) {
	return &filer_pb.GetFilerConfigurationResponse{Signature: p.sig}, nil
}

func (p *offsetPersistFakePeer) SubscribeLocalMetadata(_ *filer_pb.SubscribeMetadataRequest, stream filer_pb.HanzoFiler_SubscribeLocalMetadataServer) error {
	if err := stream.Send(&filer_pb.SubscribeMetadataResponse{
		Directory: "/buckets/org-db",
		TsNs:      p.evtTs,
		EventNotification: &filer_pb.EventNotification{
			NewEntry: &filer_pb.Entry{
				Name:       "loops",
				Attributes: &filer_pb.FuseAttributes{Mtime: time.Now().Unix(), FileMode: 0o644},
			},
			Signatures: []int32{p.sig},
		},
	}); err != nil {
		return err
	}
	// Keep the stream open and idle (no clean disconnect!) until cancelled.
	<-stream.Context().Done()
	return stream.Context().Err()
}

// TestMetaAggregator_PeriodicOffsetPersistence verifies that applied peer
// replication offsets are persisted periodically even while the peer stream
// stays open/idle (so an unclean SIGKILL/OOMKill never rewinds hours of offset).
func TestMetaAggregator_PeriodicOffsetPersistence(t *testing.T) {
	srvTLS := installMetaAggPurePQTestPKI(t)

	prevInterval := metaOffsetFlushInterval
	metaOffsetFlushInterval = 40 * time.Millisecond
	t.Cleanup(func() { metaOffsetFlushInterval = prevInterval })

	const peerSig int32 = 222
	const localSig int32 = 111
	evtTs := time.Now().UnixNano()

	peer := &offsetPersistFakePeer{sig: peerSig, evtTs: evtTs}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	pqLn := transport.WrapPurePQListener(rawLn, srvTLS)
	srv := transport.ServeStream(pqLn,
		filerwire.Dispatch(svcf.NewServerBackend(peer)),
		filerstream.Handler(svcf.NewStreamServer(peer)))
	t.Cleanup(func() { _ = srv.Close() })

	_, portStr, err := net.SplitHostPort(rawLn.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	peerAddr := pb.ServerAddress("127.0.0.1:8888." + portStr)

	memStore := newFakeMetaStore()
	f := &Filer{
		Store:         NewFilerStoreWrapper(memStore),
		Signature:     localSig,
		UniqueFilerId: localSig,
	}
	ma := NewMetaAggregator(f, pb.ServerAddress("127.0.0.1:1"), pb.DialOption{})
	t.Cleanup(ma.Shutdown)

	// Seed an initial offset so doSubscribeToOneFiler skips TraverseBfsMetadata
	// and goes straight into SubscribeLocalMetadata.
	initialTs := evtTs - int64(time.Minute)
	if err := ma.updateOffset(f, peerAddr, peerSig, initialTs); err != nil {
		t.Fatalf("seed offset: %v", err)
	}

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ma.doSubscribeToOneFiler(f, ma.self, peerAddr, initialTs, stopCh)
	}()

	// Poll readOffset WHILE the stream is still open (no clean disconnect).
	deadline := time.Now().Add(3 * time.Second)
	var persisted int64
	for time.Now().Before(deadline) {
		got, readErr := ma.readOffset(f, peerAddr, peerSig)
		if readErr == nil && got >= evtTs {
			persisted = got
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stopCh)
	<-done

	if persisted < evtTs {
		t.Fatalf("periodic offset persistence did not flush while stream was open: got %d, want >= %d", persisted, evtTs)
	}
}

// fakeMetaStore is a minimal in-memory FilerStore + KvStore for testing
// MetaAggregator offset persistence without disk or external backends.
type fakeMetaStore struct {
	entries map[util.FullPath]*Entry
	kv      map[string][]byte
	mu      chan struct{}
}

func newFakeMetaStore() *fakeMetaStore {
	s := &fakeMetaStore{
		entries: make(map[util.FullPath]*Entry),
		kv:      make(map[string][]byte),
		mu:      make(chan struct{}, 1),
	}
	s.mu <- struct{}{}
	return s
}

func (s *fakeMetaStore) GetName() string                             { return "fake-meta" }
func (s *fakeMetaStore) Initialize(util.Configuration, string) error { return nil }
func (s *fakeMetaStore) BeginTransaction(ctx context.Context) (context.Context, error) {
	return ctx, nil
}
func (s *fakeMetaStore) CommitTransaction(context.Context) error   { return nil }
func (s *fakeMetaStore) RollbackTransaction(context.Context) error { return nil }
func (s *fakeMetaStore) Shutdown()                                 {}
func (s *fakeMetaStore) InsertEntry(_ context.Context, entry *Entry) error {
	<-s.mu
	defer func() { s.mu <- struct{}{} }()
	s.entries[entry.FullPath] = entry.ShallowClone()
	return nil
}
func (s *fakeMetaStore) UpdateEntry(ctx context.Context, entry *Entry) error {
	return s.InsertEntry(ctx, entry)
}
func (s *fakeMetaStore) FindEntry(_ context.Context, fullpath util.FullPath) (*Entry, error) {
	<-s.mu
	defer func() { s.mu <- struct{}{} }()
	e, ok := s.entries[fullpath]
	if !ok {
		return nil, filer_pb.ErrNotFound
	}
	return e.ShallowClone(), nil
}
func (s *fakeMetaStore) DeleteEntry(_ context.Context, fullpath util.FullPath) error {
	<-s.mu
	defer func() { s.mu <- struct{}{} }()
	delete(s.entries, fullpath)
	return nil
}
func (s *fakeMetaStore) DeleteFolderChildren(_ context.Context, _ util.FullPath) error { return nil }
func (s *fakeMetaStore) ListDirectoryEntries(context.Context, util.FullPath, string, bool, int64, ListEachEntryFunc) (string, error) {
	return "", nil
}
func (s *fakeMetaStore) ListDirectoryPrefixedEntries(context.Context, util.FullPath, string, bool, int64, string, ListEachEntryFunc) (string, error) {
	return "", nil
}
func (s *fakeMetaStore) KvPut(_ context.Context, key []byte, value []byte) error {
	<-s.mu
	defer func() { s.mu <- struct{}{} }()
	s.kv[string(key)] = append([]byte(nil), value...)
	return nil
}
func (s *fakeMetaStore) KvGet(_ context.Context, key []byte) ([]byte, error) {
	<-s.mu
	defer func() { s.mu <- struct{}{} }()
	v, ok := s.kv[string(key)]
	if !ok {
		return nil, ErrKvNotFound
	}
	return append([]byte(nil), v...), nil
}
func (s *fakeMetaStore) KvDelete(_ context.Context, key []byte) error {
	<-s.mu
	defer func() { s.mu <- struct{}{} }()
	delete(s.kv, string(key))
	return nil
}

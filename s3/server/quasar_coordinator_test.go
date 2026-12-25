package s3server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	etcdpb "go.etcd.io/etcd/api/v3/etcdserverpb"
	mvccpb "go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"hanzo.ai/ha"
	"hanzo.ai/ha/adapters"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/quasarha"
	"hanzo.ai/ha/topology"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/sequence"
	s3topo "hanzo.ai/s3/s3/topology"
)

// fakeKineKVClient simulates shared hanzod :2379 (kine etcd v3 KV.Txn ModRevision CAS)
// in-memory with zero Raft peers.
type fakeKineKVClient struct {
	mu      sync.Mutex
	rev     int64
	kvs     map[string]*mvccpb.KeyValue
	failErr error
}

func newFakeKineKVClient() *fakeKineKVClient {
	return &fakeKineKVClient{kvs: make(map[string]*mvccpb.KeyValue)}
}

func (f *fakeKineKVClient) Close() error { return nil }

func (f *fakeKineKVClient) SetFailErr(err error) {
	f.mu.Lock()
	f.failErr = err
	f.mu.Unlock()
}

func (f *fakeKineKVClient) Get(_ context.Context, key string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return nil, f.failErr
	}
	kv, ok := f.kvs[key]
	if !ok {
		return &clientv3.GetResponse{Header: &etcdpb.ResponseHeader{Revision: f.rev}}, nil
	}
	cp := *kv
	return &clientv3.GetResponse{
		Header: &etcdpb.ResponseHeader{Revision: f.rev},
		Kvs:    []*mvccpb.KeyValue{&cp},
	}, nil
}

func (f *fakeKineKVClient) Txn(_ context.Context) clientv3.Txn {
	return &fakeKineTxn{c: f}
}

type fakeKineTxn struct {
	c      *fakeKineKVClient
	cmps   []clientv3.Cmp
	thenOp []clientv3.Op
	elseOp []clientv3.Op
}

func (t *fakeKineTxn) If(cs ...clientv3.Cmp) clientv3.Txn { t.cmps = append(t.cmps, cs...); return t }
func (t *fakeKineTxn) Then(ops ...clientv3.Op) clientv3.Txn {
	t.thenOp = append(t.thenOp, ops...)
	return t
}
func (t *fakeKineTxn) Else(ops ...clientv3.Op) clientv3.Txn {
	t.elseOp = append(t.elseOp, ops...)
	return t
}

func (t *fakeKineTxn) Commit() (*clientv3.TxnResponse, error) {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if t.c.failErr != nil {
		return nil, t.c.failErr
	}
	matched := true
	for _, cmp := range t.cmps {
		key := string(cmp.Key)
		var modRev int64
		if kv, ok := t.c.kvs[key]; ok {
			modRev = kv.ModRevision
		}
		expectedMod := int64(0)
		if u, ok := cmp.TargetUnion.(*etcdpb.Compare_ModRevision); ok && u != nil {
			expectedMod = u.ModRevision
		}
		if modRev != expectedMod {
			matched = false
			break
		}
	}
	resp := &clientv3.TxnResponse{
		Header:    &etcdpb.ResponseHeader{Revision: t.c.rev},
		Succeeded: matched,
	}
	if matched {
		for _, op := range t.thenOp {
			if op.IsPut() {
				t.c.rev++
				key := string(op.KeyBytes())
				t.c.kvs[key] = &mvccpb.KeyValue{
					Key:         []byte(key),
					Value:       append([]byte(nil), op.ValueBytes()...),
					ModRevision: t.c.rev,
				}
				resp.Header.Revision = t.c.rev
			}
		}
		return resp, nil
	}
	for _, op := range t.elseOp {
		if op.IsGet() {
			key := string(op.KeyBytes())
			rr := &etcdpb.RangeResponse{}
			if kv, ok := t.c.kvs[key]; ok {
				cp := *kv
				rr.Kvs = []*mvccpb.KeyValue{&cp}
			}
			resp.Responses = append(resp.Responses, &etcdpb.ResponseOp{
				Response: &etcdpb.ResponseOp_ResponseRange{ResponseRange: rr},
			})
		}
	}
	return resp, nil
}

func buildS3BFT4Authority(t *testing.T) ([]*quasarha.LocalVoter, *quasarha.Authority) {
	t.Helper()
	voters := make([]*quasarha.LocalVoter, 4)
	signers := make([]quasarha.VoterSigner, 4)
	names := []string{"dgx", "evo", "van", "ra"}
	for i, name := range names {
		v, err := quasarha.GenerateVoter(name, "host-"+name, 1)
		if err != nil {
			t.Fatalf("GenerateVoter(%s): %v", name, err)
		}
		voters[i] = v
		signers[i] = v
	}
	auth, err := quasarha.NewAuthority(quasarha.AuthorityConfig{
		Domain:  quasarha.DomainDataS3,
		Profile: topology.ProfileBFT4,
		Voters:  signers,
	})
	if err != nil {
		t.Fatalf("NewAuthority(ProfileBFT4): %v", err)
	}
	return voters, auth
}

func newQuasarTestTopology() *s3topo.Topology {
	return s3topo.NewTopology("test", sequence.NewMemorySequencer(), 1<<30, 5, false)
}

func TestQuasarCoordinator_KineStoreZeroRaftElectionAndFailover(t *testing.T) {
	ctx := context.Background()
	fk := newFakeKineKVClient()
	_, auth := buildS3BFT4Authority(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	peers := []pb.ServerAddress{
		"10.0.0.19:9333",
		"10.0.0.57:9333",
		"10.0.0.235:9333",
	}

	var healthyMu sync.Mutex
	unhealthy := make(map[string]bool)
	probeHealth := func(_ context.Context, m ha.Member) bool {
		healthyMu.Lock()
		defer healthyMu.Unlock()
		return !unhealthy[m.ID]
	}

	coords := make([]*QuasarCoordinator, len(peers))
	topos := make([]*s3topo.Topology, len(peers))
	for i, self := range peers {
		topos[i] = newQuasarTestTopology()
		c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
			Topo:      topos[i],
			Self:      self,
			Peers:     peers,
			Endpoints: []string{"127.0.0.1:2379"},
			KineDial: func([]string, time.Duration) (kine.KVClient, error) {
				return fk, nil
			},
			LeaseTTL:    10 * time.Second,
			Authority:   auth,
			ProbeHealth: probeHealth,
			Now:         nowFn,
		})
		if err != nil {
			t.Fatalf("NewQuasarCoordinator(%s): %v", self, err)
		}
		defer c.Stop()
		topos[i].Coordinator = c
		coords[i] = c
	}

	// Reconcile all 3 masters: strictly ONE master holds the Epoch 1 Quasar lease.
	writerIdx := -1
	for i, c := range coords {
		if _, err := c.Reconcile(ctx); err != nil {
			t.Fatalf("initial Reconcile(%d): %v", i, err)
		}
		if c.IsWriter() {
			if writerIdx != -1 {
				t.Fatalf("split-brain: both %d and %d claim writer", writerIdx, i)
			}
			writerIdx = i
		}
	}
	if writerIdx == -1 {
		t.Fatal("expected one master to acquire the initial Quasar lease")
	}
	writerAddr := peers[writerIdx]
	if got := coords[writerIdx].FencingEpoch(); got != 1 {
		t.Fatalf("initial writer epoch = %d, want 1", got)
	}
	initialLease, ok := coords[writerIdx].ActiveLease()
	if !ok || initialLease.QuasarCert == nil {
		t.Fatalf("expected active certified Quasar lease on writer, got ok=%t lease=%+v", ok, initialLease)
	}

	// Non-writers must refuse allocation with ErrNotWriter and advertise the writer.
	// Even if SetMembers receives a stale subset, it must NEVER override the Quasar lease.
	for i, c := range coords {
		if i == writerIdx {
			continue
		}
		c.SetMembers(peers[i], []pb.ServerAddress{peers[i]})
		if c.IsWriter() {
			t.Fatalf("non-writer %d became writer via SetMembers (must be lease-governed)", i)
		}
		if c.Writer() != writerAddr {
			t.Fatalf("non-writer %d Writer() = %q, want %q", i, c.Writer(), writerAddr)
		}
		if _, _, err := c.AllocateVolumeId(1); !errors.Is(err, s3topo.ErrNotWriter) {
			t.Fatalf("non-writer %d AllocateVolumeId = %v, want ErrNotWriter", i, err)
		}
		if _, err := c.NextFileId(1); !errors.Is(err, s3topo.ErrNotWriter) {
			t.Fatalf("non-writer %d NextFileId = %v, want ErrNotWriter", i, err)
		}
	}

	// Active writer allocates volume and file IDs at Epoch 1.
	s1, e1, err := coords[writerIdx].AllocateVolumeId(3)
	if err != nil || s1 != 1 || e1 != 3 {
		t.Fatalf("writer AllocateVolumeId(3) = [%d,%d] err=%v, want [1,3]", s1, e1, err)
	}
	if _, err := coords[writerIdx].NextFileId(2); err != nil {
		t.Fatalf("writer NextFileId: %v", err)
	}

	// Simulate writer crash + lease TTL expiry -> standby master takes over at Epoch 2.
	healthyMu.Lock()
	unhealthy[string(writerAddr)] = true
	healthyMu.Unlock()
	advance(11 * time.Second)

	// Old writer self-fences immediately on expired TTL even before reconcile.
	if coords[writerIdx].IsWriter() {
		t.Fatal("former writer must self-fence immediately once lease TTL expires")
	}
	if _, _, err := coords[writerIdx].AllocateVolumeId(1); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("expired writer AllocateVolumeId = %v, want ErrNotWriter", err)
	}

	newWriterIdx := -1
	for i, c := range coords {
		if i == writerIdx {
			continue
		}
		if _, err := c.Reconcile(ctx); err != nil {
			t.Fatalf("failover Reconcile(%d): %v", i, err)
		}
		if c.IsWriter() {
			if newWriterIdx != -1 {
				t.Fatalf("split-brain after failover: %d and %d both writers", newWriterIdx, i)
			}
			newWriterIdx = i
		}
	}
	if newWriterIdx == -1 || newWriterIdx == writerIdx {
		t.Fatalf("expected healthy standby takeover, got newWriterIdx=%d (old=%d)", newWriterIdx, writerIdx)
	}
	if got := coords[newWriterIdx].FencingEpoch(); got != 2 {
		t.Fatalf("failover epoch = %d, want 2", got)
	}
	newLease, ok := coords[newWriterIdx].ActiveLease()
	if !ok || newLease.Epoch != 2 {
		t.Fatalf("expected active epoch 2 lease on new writer, got ok=%t lease=%+v", ok, newLease)
	}

	// Out-of-band floor observation prevents volume ID reuse after failover.
	coords[newWriterIdx].ObserveMaxVolumeId(e1)
	s2, e2, err := coords[newWriterIdx].AllocateVolumeId(2)
	if err != nil || s2 != 4 || e2 != 5 {
		t.Fatalf("new writer AllocateVolumeId(2) = [%d,%d] err=%v, want [4,5]", s2, e2, err)
	}

	// Fence verification: deposed writer attempting to replay Epoch 1 against the
	// monotonic fence (or observing Epoch 2) is rejected as stale.
	if err := coords[writerIdx].ObserveLease(newLease); err != nil {
		t.Fatalf("former writer ObserveLease(epoch 2): %v", err)
	}
	if err := coords[writerIdx].ObserveLease(initialLease); !errors.Is(err, ErrQuasarStaleEpoch) {
		t.Fatalf("expected ErrQuasarStaleEpoch when replaying epoch 1 after epoch 2, got %v", err)
	}

	// Fail-closed on shared hanzod :2379 outage.
	fk.SetFailErr(errors.New("hanzod :2379 unreachable"))
	if _, err := coords[newWriterIdx].Reconcile(ctx); !errors.Is(err, ErrQuasarQuorumLost) {
		t.Fatalf("expected ErrQuasarQuorumLost on :2379 outage, got %v", err)
	}
	if !coords[newWriterIdx].IsWriter() {
		t.Fatal("a lease that stands must outlive a question without an answer")
	}
	if _, _, err := coords[newWriterIdx].AllocateVolumeId(1); !errors.Is(err, s3topo.ErrNotWriter) || !errors.Is(err, ErrQuasarQuorumLost) {
		t.Fatalf("AllocateVolumeId during quorum loss = %v, want ErrNotWriter and ErrQuasarQuorumLost", err)
	}
	advance(30 * time.Second)
	if _, err := coords[newWriterIdx].Reconcile(ctx); !errors.Is(err, ErrQuasarQuorumLost) || coords[newWriterIdx].IsWriter() {
		t.Fatalf("writer=%t err=%v: a writer stops when its lease runs out", coords[newWriterIdx].IsWriter(), err)
	}
}

func TestQuasarCoordinator_BFT4QuorumLossFailClosedAndRecovery(t *testing.T) {
	ctx := context.Background()
	_, auth := buildS3BFT4Authority(t)

	// 4 independent Quasar lease peers (ProfileBFT4 requires 3/4 quorum).
	storePeers := []*lease.MemoryStore{
		lease.NewMemoryStore("dgx"),
		lease.NewMemoryStore("evo"),
		lease.NewMemoryStore("van"),
		lease.NewMemoryStore("ra"),
	}
	qStore, err := lease.NewQuorumStore(
		topology.ProfileBFT4,
		storePeers[0], storePeers[1], storePeers[2], storePeers[3],
	)
	if err != nil {
		t.Fatalf("NewQuorumStore(ProfileBFT4): %v", err)
	}

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 15, 5, 30, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// Simulate EVO offline initially: 3/4 peers online satisfies BFT4 quorum (3/4).
	storePeers[1].SetAvailable(false)
	stateStore := NewMemoryQuasarStateStore(auth)

	masters := []pb.ServerAddress{"10.0.0.19:9333", "10.0.0.235:9333"}
	m0, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:       newQuasarTestTopology(),
		Self:       masters[0],
		Peers:      masters,
		Store:      qStore,
		StateStore: stateStore,
		LeaseTTL:   8 * time.Second,
		Authority:  auth,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator m0: %v", err)
	}
	defer m0.Stop()

	m1, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:       newQuasarTestTopology(),
		Self:       masters[1],
		Peers:      masters,
		Store:      qStore,
		StateStore: stateStore,
		LeaseTTL:   8 * time.Second,
		Authority:  auth,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator m1: %v", err)
	}
	defer m1.Stop()

	if _, err := m0.Reconcile(ctx); err != nil {
		t.Fatalf("m0 Reconcile with 3/4 BFT peers: %v", err)
	}
	if _, err := m1.Reconcile(ctx); err != nil {
		t.Fatalf("m1 Reconcile with 3/4 BFT peers: %v", err)
	}
	if m0.IsWriter() == m1.IsWriter() {
		t.Fatalf("expected exactly one writer among 2 masters, got m0=%t m1=%t", m0.IsWriter(), m1.IsWriter())
	}

	// Drop another peer (ra): only 2/4 remain (< 3/4 BFT4 quorum) -> MUST fail closed.
	storePeers[3].SetAvailable(false)
	advance(9 * time.Second)
	for _, m := range []*QuasarCoordinator{m0, m1} {
		_, err := m.Reconcile(ctx)
		if !errors.Is(err, ErrQuasarQuorumLost) {
			t.Fatalf("expected ErrQuasarQuorumLost with 2/4 peers, got %v", err)
		}
		if m.IsWriter() {
			t.Fatal("master must fail closed when BFT4 quorum drops to 2/4")
		}
	}

	// Recover ra (3/4 back) and advance past lease TTL -> exactly one master recovers at higher epoch.
	storePeers[3].SetAvailable(true)
	advance(9 * time.Second)
	if _, err := m0.Reconcile(ctx); err != nil {
		t.Fatalf("m0 recovery Reconcile: %v", err)
	}
	if _, err := m1.Reconcile(ctx); err != nil {
		t.Fatalf("m1 recovery Reconcile: %v", err)
	}
	if m0.IsWriter() == m1.IsWriter() {
		t.Fatalf("expected single writer after recovery, got m0=%t m1=%t", m0.IsWriter(), m1.IsWriter())
	}
	if m0.FencingEpoch() < 2 && m1.FencingEpoch() < 2 {
		t.Fatalf("expected monotonic epoch >= 2 after expiry takeover, got m0=%d m1=%d", m0.FencingEpoch(), m1.FencingEpoch())
	}
}

func TestQuasarCoordinator_ConcurrentLifecycleAndRace(t *testing.T) {
	fk := newFakeKineKVClient()
	peers := []pb.ServerAddress{
		"127.0.0.1:9333",
		"127.0.0.1:9334",
		"127.0.0.1:9335",
		"127.0.0.1:9336", // even-count 4-master set (impossible under Raft odd-only rule)
	}

	coords := make([]*QuasarCoordinator, len(peers))
	servers := make([]*MasterServer, len(peers))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i, self := range peers {
		topo := newQuasarTestTopology()
		c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
			Topo:          topo,
			Self:          self,
			Peers:         peers,
			Endpoints:     []string{"127.0.0.1:2379"},
			KineDial:      func([]string, time.Duration) (kine.KVClient, error) { return fk, nil },
			LeaseTTL:      2 * time.Second,
			RenewInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewQuasarCoordinator(%d): %v", i, err)
		}
		topo.Coordinator = c
		coords[i] = c
		servers[i] = &MasterServer{
			option:           &MasterOption{Master: self},
			Topo:             topo,
			coordinatorPeers: make(map[string]pb.ServerAddress),
		}
		servers[i].StartCoordinator(ctx)
		defer servers[i].Shutdown()
	}

	// Concurrent reads, status handler calls, advisory SetMembers, and ID allocations under -race.
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 40; iter++ {
				idx := (id + iter) % len(coords)
				c := coords[idx]
				_ = c.IsWriter()
				_ = c.Writer()
				_ = c.Members()
				_ = c.FencingEpoch()
				c.SetMembers(peers[idx], peers)
				_, _, _ = c.AllocateVolumeId(1)
				_, _ = c.NextFileId(1)

				req := httptest.NewRequest(http.MethodGet, "/cluster/status", nil)
				rec := httptest.NewRecorder()
				servers[idx].ClusterStatusHandler(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("ClusterStatusHandler status = %d, want 200", rec.Code)
					return
				}
				var status ClusterStatusResult
				if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
					t.Errorf("ClusterStatusHandler unmarshal: %v", err)
					return
				}
				if status.CoordinatorMode != "quasar" {
					t.Errorf("CoordinatorMode = %q, want quasar", status.CoordinatorMode)
					return
				}
			}
		}(worker)
	}
	wg.Wait()

	// Exactly one active writer across all 4 masters.
	writers := 0
	for _, c := range coords {
		if c.IsWriter() {
			writers++
		}
	}
	if writers != 1 {
		t.Fatalf("expected exactly 1 writer among 4 masters, got %d", writers)
	}

	// Clean Shutdown stops background loops without races.
	for _, ms := range servers {
		ms.Shutdown()
	}
	for i, c := range coords {
		if c.IsWriter() {
			t.Fatalf("master %d still reports IsWriter after Shutdown()", i)
		}
	}
}

func TestQuasarCoordinator_RequiresStoreOrEndpoints(t *testing.T) {
	_, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo: newQuasarTestTopology(),
		Self: "127.0.0.1:9333",
	})
	if err == nil {
		t.Fatal("expected error when neither Store nor Endpoints is provided")
	}
}

func TestQuasarCoordinator_VerifyMetadataWriteRejectsStaleEpoch(t *testing.T) {
	fk := newFakeKineKVClient()
	_, auth := buildS3BFT4Authority(t)
	now := time.Now().UTC()
	c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:      newQuasarTestTopology(),
		Self:      "10.0.0.19:9333",
		Endpoints: []string{"127.0.0.1:2379"},
		KineDial:  func([]string, time.Duration) (kine.KVClient, error) { return fk, nil },
		Authority: auth,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator: %v", err)
	}
	defer c.Stop()

	if _, err := c.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	l1, ok := c.ActiveLease()
	if !ok || l1.Epoch != 1 {
		t.Fatalf("expected epoch 1 lease, got ok=%t lease=%+v", ok, l1)
	}

	// Simulate another master advancing to epoch 2 with a real Quasar cert.
	haL2 := ha.Lease{
		Key:   DefaultQuasarMasterLeaseKey,
		Owner: ha.Member{ID: "10.0.0.235:9333", Addr: "10.0.0.235:9333"},
		Round: 2,
	}
	cert2, err := auth.CertifyLease(context.Background(), haL2)
	if err != nil {
		t.Fatalf("CertifyLease: %v", err)
	}
	l2 := lease.WriterLease{
		Key:        DefaultQuasarMasterLeaseKey,
		Node:       "10.0.0.235:9333",
		Addr:       "10.0.0.235:9333",
		Epoch:      2,
		UpdatedAt:  now,
		ExpiresAt:  now.Add(15 * time.Second),
		QuasarCert: cert2,
	}
	if err := c.ObserveLease(l2); err != nil {
		t.Fatalf("ObserveLease(epoch 2): %v", err)
	}
	if c.IsWriter() {
		t.Fatal("master must immediately step down when higher epoch 2 lease is observed")
	}
	if got := c.Writer(); got != pb.ServerAddress("10.0.0.235:9333") {
		t.Fatalf("Writer() = %q, want 10.0.0.235:9333", got)
	}
	if err := c.ObserveLease(l1); !errors.Is(err, ErrQuasarStaleEpoch) {
		t.Fatalf("expected ErrQuasarStaleEpoch for stale epoch 1, got %v", err)
	}
}

func TestQuasarCoordinator_AllocationHistoryAndSupersededWriterRejection(t *testing.T) {
	ctx := context.Background()
	fk := newFakeKineKVClient()
	_, auth := buildS3BFT4Authority(t)

	// Independent clocks simulate clock skew / delayed expiration on former writer A.
	t0 := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)
	var muA, muB sync.Mutex
	nowA := t0
	nowB := t0

	peers := []pb.ServerAddress{"10.0.0.19:9333", "10.0.0.235:9333"}
	unhealthy := map[string]bool{}
	var healthMu sync.Mutex
	probe := func(_ context.Context, m ha.Member) bool {
		healthMu.Lock()
		defer healthMu.Unlock()
		return !unhealthy[m.ID]
	}

	topoA := newQuasarTestTopology()
	cA, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:        topoA,
		Self:        peers[0],
		Peers:       peers,
		Endpoints:   []string{"127.0.0.1:2379"},
		KineDial:    func([]string, time.Duration) (kine.KVClient, error) { return fk, nil },
		LeaseTTL:    10 * time.Second,
		Authority:   auth,
		ProbeHealth: probe,
		Now: func() time.Time {
			muA.Lock()
			defer muA.Unlock()
			return nowA
		},
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator A: %v", err)
	}
	defer cA.Stop()
	topoA.Coordinator = cA
	msA := &MasterServer{
		option:           &MasterOption{Master: peers[0]},
		Topo:             topoA,
		coordinatorPeers: make(map[string]pb.ServerAddress),
	}

	topoB := newQuasarTestTopology()
	cB, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:        topoB,
		Self:        peers[1],
		Peers:       peers,
		Endpoints:   []string{"127.0.0.1:2379"},
		KineDial:    func([]string, time.Duration) (kine.KVClient, error) { return fk, nil },
		LeaseTTL:    10 * time.Second,
		Authority:   auth,
		ProbeHealth: probe,
		Now: func() time.Time {
			muB.Lock()
			defer muB.Unlock()
			return nowB
		},
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator B: %v", err)
	}
	defer cB.Stop()
	topoB.Coordinator = cB
	msB := &MasterServer{
		option:           &MasterOption{Master: peers[1]},
		Topo:             topoB,
		coordinatorPeers: make(map[string]pb.ServerAddress),
	}

	// Elect initial writer (deterministic Rendezvous preference picks one of A/B).
	if _, err := cA.Reconcile(ctx); err != nil {
		t.Fatalf("cA Reconcile: %v", err)
	}
	if _, err := cB.Reconcile(ctx); err != nil {
		t.Fatalf("cB Reconcile: %v", err)
	}
	var (
		formerCoord, newCoord *QuasarCoordinator
		formerMS, newMS       *MasterServer
		formerAddr            pb.ServerAddress
		advanceNewClock       func(time.Duration)
	)
	if cA.IsWriter() {
		formerCoord, newCoord = cA, cB
		formerMS, newMS = msA, msB
		formerAddr = peers[0]
		advanceNewClock = func(d time.Duration) {
			muB.Lock()
			nowB = nowB.Add(d)
			muB.Unlock()
		}
	} else {
		formerCoord, newCoord = cB, cA
		formerMS, newMS = msB, msA
		formerAddr = peers[1]
		advanceNewClock = func(d time.Duration) {
			muA.Lock()
			nowA = nowA.Add(d)
			muA.Unlock()
		}
	}

	// 1. Former writer (Epoch 1) mints TopologyID and allocates volume + file IDs
	//    through the shared Quasar authority.
	topoID1, err := formerCoord.EnsureTopologyId()
	if err != nil || topoID1 == "" {
		t.Fatalf("former EnsureTopologyId = (%q,%v)", topoID1, err)
	}
	v1, err := formerMS.Topo.NextVolumeId()
	if err != nil || v1 != 1 {
		t.Fatalf("former NextVolumeId = (%d,%v), want 1", v1, err)
	}
	s1, e1, err := formerCoord.AllocateVolumeId(3)
	if err != nil || s1 != 2 || e1 != 4 {
		t.Fatalf("former AllocateVolumeId(3) = [%d,%d] err=%v, want [2,4]", s1, e1, err)
	}
	f1, err := formerCoord.NextFileId(5)
	if err != nil || f1 != 1 {
		t.Fatalf("former NextFileId(5) = (%d,%v), want 1", f1, err)
	}
	formerLease, ok := formerCoord.ActiveLease()
	if !ok || formerLease.Epoch != 1 {
		t.Fatalf("expected Epoch 1 active lease on former writer, got ok=%t lease=%+v", ok, formerLease)
	}

	// 2. Former writer stalls; standby master advances past TTL and wins Epoch 2 takeover.
	//    Crucially, former writer's own clock has NOT advanced (still believes TTL active!).
	healthMu.Lock()
	unhealthy[string(formerAddr)] = true
	healthMu.Unlock()
	advanceNewClock(11 * time.Second)

	if _, err := newCoord.Reconcile(ctx); err != nil {
		t.Fatalf("newCoord takeover Reconcile: %v", err)
	}
	if !newCoord.IsWriter() || newCoord.FencingEpoch() != 2 {
		t.Fatalf("expected newCoord to be writer at Epoch 2, got isWriter=%t epoch=%d", newCoord.IsWriter(), newCoord.FencingEpoch())
	}

	// 3. New writer MUST inherit exact MaxVolumeId=4, MaxFileID=5, and TopologyID
	//    from shared Quasar authority BEFORE any volume-server heartbeat arrives.
	if gotMax := newMS.Topo.GetMaxVolumeId(); gotMax != 4 {
		t.Fatalf("new writer MaxVolumeId = %d, want 4 inherited from Quasar state", gotMax)
	}
	if gotTopoID := newMS.Topo.GetTopologyId(); gotTopoID != topoID1 {
		t.Fatalf("new writer TopologyID = %q, want %q", gotTopoID, topoID1)
	}
	vNext, err := newMS.Topo.NextVolumeId()
	if err != nil || vNext != 5 {
		t.Fatalf("new writer NextVolumeId = (%d,%v), want 5 (monotonic after 4)", vNext, err)
	}
	fNext, err := newCoord.NextFileId(2)
	if err != nil || fNext != f1+fileIDRun {
		t.Fatalf("new writer NextFileId(2) = (%d,%v), want %d, behind the former writer's run", fNext, err, f1+fileIDRun)
	}
	if _, err := newMS.CollectionDelete(ctx, &master_pb.CollectionDeleteRequest{Name: "empty"}); err != nil {
		t.Fatalf("active Epoch 2 writer CollectionDelete: %v", err)
	}
	if _, err := newMS.VolumeMarkReadonly(ctx, &master_pb.VolumeMarkReadonlyRequest{VolumeId: 1, IsReadonly: true}); err != nil {
		t.Fatalf("active Epoch 2 writer VolumeMarkReadonly: %v", err)
	}

	// 4. Superseded Epoch 1 former writer attempts allocations & protected master mutations
	//    while its own local clock still thinks its Epoch 1 lease is valid.
	//    First check hits live Quasar store and MUST reject + fence immediately.
	if _, err := formerMS.Topo.NextVolumeId(); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("superseded writer NextVolumeId = %v, want ErrNotWriter", err)
	}
	if formerMS.Topo.IsWriter() {
		t.Fatal("superseded writer must have stepped down after authority check")
	}
	if _, err := formerCoord.NextFileId(1); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("superseded writer NextFileId = %v, want ErrNotWriter", err)
	}
	if _, err := formerMS.Assign(ctx, &master_pb.AssignRequest{Count: 1}); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("superseded writer Assign = %v, want ErrNotWriter", err)
	}
	if _, err := formerMS.VolumeGrow(ctx, &master_pb.VolumeGrowRequest{WritableVolumeCount: 1}); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("superseded writer VolumeGrow = %v, want ErrNotWriter", err)
	}
	if _, err := formerMS.CollectionDelete(ctx, &master_pb.CollectionDeleteRequest{Name: "empty"}); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("superseded writer CollectionDelete = %v, want ErrNotWriter", err)
	}
	if _, err := formerMS.VolumeMarkReadonly(ctx, &master_pb.VolumeMarkReadonlyRequest{VolumeId: 1, IsReadonly: true}); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("superseded writer VolumeMarkReadonly = %v, want ErrNotWriter", err)
	}
	if _, err := formerMS.VacuumVolume(ctx, &master_pb.VacuumVolumeRequest{VolumeId: 1}); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("superseded writer VacuumVolume = %v, want ErrNotWriter", err)
	}

	// 5. Direct stale Epoch 1 write against shared QuasarStateStore MUST also fail closed
	//    with ErrQuasarStaleEpoch and leave MaxVolumeID=5 untouched.
	stateKey := DefaultQuasarMasterLeaseKey + quasarStateSuffix
	curRec, err := newCoord.stateStore.Load(ctx, stateKey)
	if err != nil || !curRec.Exists {
		t.Fatalf("Load shared Quasar state: rec=%+v err=%v", curRec, err)
	}
	_, _, staleCommitErr := newCoord.stateStore.Commit(ctx, stateKey, curRec.ModRev, QuasarMasterState{
		Epoch:       formerLease.Epoch,
		Writer:      formerLease.Node,
		TopologyID:  topoID1,
		MaxVolumeID: 999,
		MaxFileID:   999,
		UpdatedAt:   t0,
		QuasarCert:  formerLease.QuasarCert,
	})
	if !errors.Is(staleCommitErr, ErrQuasarStaleEpoch) {
		t.Fatalf("expected ErrQuasarStaleEpoch on direct stale Epoch 1 state commit, got %v", staleCommitErr)
	}
	afterRec, err := newCoord.stateStore.Load(ctx, stateKey)
	if err != nil || afterRec.State.MaxVolumeID != 5 || afterRec.State.Epoch != 2 {
		t.Fatalf("shared Quasar state corrupted after rejected stale write: %+v err=%v", afterRec, err)
	}
}

func TestQuasarCoordinator_CanonicalS3DataPlaneParity(t *testing.T) {
	spec, ok := adapters.DataPlaneByName("s3")
	if !ok {
		t.Fatal("adapters.DataPlaneByName(\"s3\") returned !ok")
	}
	canonical := CanonicalS3DataPlane()
	if canonical != spec {
		t.Fatalf("CanonicalS3DataPlane() = %+v, want %+v", canonical, spec)
	}
	if spec.LeaseKey != "/hanzo/ha/s3/master" {
		t.Fatalf("canonical S3 LeaseKey = %q, want /hanzo/ha/s3/master", spec.LeaseKey)
	}
	if spec.LeaseKey != DefaultQuasarMasterLeaseKey {
		t.Fatalf("DefaultQuasarMasterLeaseKey = %q, want %q", DefaultQuasarMasterLeaseKey, spec.LeaseKey)
	}
	if spec.Domain != quasarha.DomainDataS3 {
		t.Fatalf("canonical S3 Domain = %q, want %q", spec.Domain, quasarha.DomainDataS3)
	}

	// Non-S3 Quasar authority domain must be rejected fail-closed.
	signers := make([]quasarha.VoterSigner, 4)
	for i, name := range []string{"dgx", "evo", "van", "ra"} {
		v, err := quasarha.GenerateVoter(name, "host-"+name, 1)
		if err != nil {
			t.Fatalf("GenerateVoter(%s): %v", name, err)
		}
		signers[i] = v
	}
	sqlAuth, err := quasarha.NewAuthority(quasarha.AuthorityConfig{
		Domain:  quasarha.DomainDataSQL,
		Profile: topology.ProfileBFT4,
		Voters:  signers,
	})
	if err != nil {
		t.Fatalf("NewAuthority(SQL): %v", err)
	}
	_, err = NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:      newQuasarTestTopology(),
		Self:      "127.0.0.1:9333",
		Endpoints: []string{"127.0.0.1:2379"},
		KineDial:  func([]string, time.Duration) (kine.KVClient, error) { return newFakeKineKVClient(), nil },
		Authority: sqlAuth,
	})
	if !errors.Is(err, quasarha.ErrCertInvalid) {
		t.Fatalf("expected ErrCertInvalid for non-S3 authority domain, got %v", err)
	}
}

func TestQuasarCoordinator_KineRequirePQ_FailClosedAndPQTLS(t *testing.T) {
	// 1. Direct NewQuasarCoordinator fails closed when KineRequirePQ=true and KineTLSConfig==nil.
	_, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:          newQuasarTestTopology(),
		Self:          "127.0.0.1:9333",
		Endpoints:     []string{"127.0.0.1:2379"},
		KineRequirePQ: true,
	})
	if !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("NewQuasarCoordinator(KineRequirePQ=true, TLS=nil) = %v, want kine.ErrPQConfigRequired", err)
	}

	// 2. LoadKinePQTLSConfigFromEnv unconditionally fails closed when no cert/CA set.
	t.Setenv("HANZO_HA_TLS_CERT", "")
	t.Setenv("HANZO_HA_TLS_KEY", "")
	t.Setenv("HANZO_HA_TLS_CA", "")
	if cfg, req, envErr := LoadKinePQTLSConfigFromEnv(); !errors.Is(envErr, kine.ErrPQConfigRequired) || !req || cfg != nil {
		t.Fatalf("LoadKinePQTLSConfigFromEnv(no TLS) = (%v, %v, %v), want kine.ErrPQConfigRequired", cfg, req, envErr)
	}

	// 3. With a TLS config provided, kine.Store unconditionally pins TLS 1.3 + MLKEM1024 only.
	c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:          newQuasarTestTopology(),
		Self:          "127.0.0.1:9333",
		Endpoints:     []string{"127.0.0.1:2379"},
		KineTLSConfig: &tls.Config{ServerName: "quasar.hanzo.svc"},
		KineRequirePQ: true,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator with PQ TLSConfig: %v", err)
	}
	defer c.Stop()
	if c.LeaseKey() != "/hanzo/ha/s3/master" {
		t.Fatalf("LeaseKey() = %q, want /hanzo/ha/s3/master", c.LeaseKey())
	}
	pqCfg := c.KineTLSConfig()
	if pqCfg == nil {
		t.Fatal("expected non-nil Pure-PQ-pinned KineTLSConfig()")
	}
	if pqCfg.MinVersion != tls.VersionTLS13 || len(pqCfg.CurvePreferences) != 1 ||
		pqCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("KineTLSConfig not strict MLKEM1024-pinned: min=%x curves=%v", pqCfg.MinVersion, pqCfg.CurvePreferences)
	}

	// 4. Pure-PQ mode via KinePurePQ=true pins exclusively TLS 1.3 + MLKEM1024.
	cPure, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:          newQuasarTestTopology(),
		Self:          "127.0.0.1:9333",
		Endpoints:     []string{"127.0.0.1:2379"},
		KineTLSConfig: &tls.Config{ServerName: "quasar.hanzo.svc"},
		KinePurePQ:    true,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator with Pure-PQ TLSConfig: %v", err)
	}
	defer cPure.Stop()
	pureCfg := cPure.KineTLSConfig()
	if pureCfg == nil {
		t.Fatal("expected non-nil Pure-PQ KineTLSConfig()")
	}
	if pureCfg.MinVersion != tls.VersionTLS13 || len(pureCfg.CurvePreferences) != 1 || pureCfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("KineTLSConfig not Pure-PQ MLKEM1024-pinned: min=%x curves=%v", pureCfg.MinVersion, pureCfg.CurvePreferences)
	}

	// 5. KinePurePQFromEnv is unconditionally true.
	if !KinePurePQFromEnv() {
		t.Fatal("expected KinePurePQFromEnv() == true unconditionally")
	}
}

func TestQuasarCoordinator_DemoteOnQuorumLossHook(t *testing.T) {
	ctx := context.Background()
	fk := newFakeKineKVClient()
	_, auth := buildS3BFT4Authority(t)

	var demoteCount atomic.Int32
	var late atomic.Int64
	c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Now:       func() time.Time { return time.Now().Add(time.Duration(late.Load())) },
		Topo:      newQuasarTestTopology(),
		Self:      "10.0.0.19:9333",
		Endpoints: []string{"127.0.0.1:2379"},
		KineDial:  func([]string, time.Duration) (kine.KVClient, error) { return fk, nil },
		Authority: auth,
		OnDemote:  func() { demoteCount.Add(1) },
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator: %v", err)
	}
	defer c.Stop()

	if _, err := c.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !c.IsWriter() {
		t.Fatal("expected coordinator to become writer")
	}
	if got := demoteCount.Load(); got != 0 {
		t.Fatalf("expected 0 demotions while healthy, got %d", got)
	}

	// Quorum lost for longer than the lease lasts: the writer steps down.
	fk.SetFailErr(errors.New("quorum unreachable"))
	late.Store(int64(time.Minute))
	if _, err := c.Reconcile(ctx); !errors.Is(err, ErrQuasarQuorumLost) {
		t.Fatalf("expected ErrQuasarQuorumLost, got %v", err)
	}
	if c.IsWriter() {
		t.Fatal("expected writer to be demoted on quorum loss")
	}
	if got := demoteCount.Load(); got < 1 {
		t.Fatalf("expected OnDemote hook to fire via S3Coordinator.DemoteOnQuorumLoss(), got %d", got)
	}
}

func TestLoadKinePQTLSConfigFromEnv_ZeroEnvDefaultBundle(t *testing.T) {
	t.Setenv("HANZO_HA_TLS_CERT", "")
	t.Setenv("HANZO_HA_TLS_KEY", "")
	t.Setenv("HANZO_HA_TLS_CA", "")
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")

	pki := mintServerTestMLDSA65PKI(t, pb.DefaultPQTLSServerName)
	bundleDir := t.TempDir()
	for src, dst := range map[string]string{
		pki.caPath:   "ca.crt",
		pki.certPath: "tls.crt",
		pki.keyPath:  "tls.key",
	} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, dst), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", dst, err)
		}
	}

	// 1. Zero-env resolution loads the canonical bundle with strict MLKEM1024-only Pure-PQ TLS.
	cfg, req, err := loadKinePQTLSConfigFromEnv(bundleDir)
	if err != nil || !req || cfg == nil {
		t.Fatalf("loadKinePQTLSConfigFromEnv(bundleDir) = (%v, %v, %v), want valid Pure-PQ TLS config", cfg, req, err)
	}
	if cfg.MinVersion != tls.VersionTLS13 || len(cfg.CurvePreferences) != 1 || cfg.CurvePreferences[0] != tls.MLKEM1024 {
		t.Fatalf("expected MLKEM1024-only TLS 1.3, got min=%x curves=%v", cfg.MinVersion, cfg.CurvePreferences)
	}
	if len(cfg.Certificates) != 1 || cfg.RootCAs == nil {
		t.Fatalf("expected leaf cert and RootCAs from default bundle, got certs=%d rootCAs=%v", len(cfg.Certificates), cfg.RootCAs)
	}
	if cfg.ServerName != pb.DefaultPQTLSServerName {
		t.Fatalf("ServerName = %q, want %q", cfg.ServerName, pb.DefaultPQTLSServerName)
	}

	// 2. Explicit HANZO_ZAP_TLS_SERVER_NAME overrides default ServerName.
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "custom-ha.hanzo.internal")
	cfgSN, _, err := loadKinePQTLSConfigFromEnv(bundleDir)
	if err != nil {
		t.Fatalf("loadKinePQTLSConfigFromEnv(custom SN): %v", err)
	}
	if cfgSN.ServerName != "custom-ha.hanzo.internal" {
		t.Fatalf("ServerName = %q, want custom-ha.hanzo.internal", cfgSN.ServerName)
	}
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")

	// 3. Explicit HANZO_HA_TLS_{CERT,KEY,CA} overrides the default bundle.
	overridePKI := mintServerTestMLDSA65PKI(t, "override.ha.test")
	t.Setenv("HANZO_HA_TLS_CERT", overridePKI.certPath)
	t.Setenv("HANZO_HA_TLS_KEY", overridePKI.keyPath)
	t.Setenv("HANZO_HA_TLS_CA", overridePKI.caPath)
	cfgOver, _, err := loadKinePQTLSConfigFromEnv(bundleDir)
	if err != nil {
		t.Fatalf("loadKinePQTLSConfigFromEnv(explicit override): %v", err)
	}
	leaf, err := x509.ParseCertificate(cfgOver.Certificates[0].Certificate[0])
	if err != nil || leaf.Subject.CommonName != "override.ha.test" {
		t.Fatalf("override leaf CN = %q (err=%v), want override.ha.test", leaf.Subject.CommonName, err)
	}

	// 4. Missing or incomplete default bundle fails closed when env vars are unset.
	t.Setenv("HANZO_HA_TLS_CERT", "")
	t.Setenv("HANZO_HA_TLS_KEY", "")
	t.Setenv("HANZO_HA_TLS_CA", "")
	if badCfg, badReq, badErr := loadKinePQTLSConfigFromEnv(filepath.Join(t.TempDir(), "absent")); !errors.Is(badErr, kine.ErrPQConfigRequired) || !badReq || badCfg != nil {
		t.Fatalf("loadKinePQTLSConfigFromEnv(absent) = (%v, %v, %v), want kine.ErrPQConfigRequired", badCfg, badReq, badErr)
	}
	if err := os.Remove(filepath.Join(bundleDir, "tls.key")); err != nil {
		t.Fatalf("remove tls.key: %v", err)
	}
	if badCfg, badReq, badErr := loadKinePQTLSConfigFromEnv(bundleDir); !errors.Is(badErr, kine.ErrPQConfigRequired) || !badReq || badCfg != nil {
		t.Fatalf("loadKinePQTLSConfigFromEnv(incomplete) = (%v, %v, %v), want kine.ErrPQConfigRequired", badCfg, badReq, badErr)
	}
}

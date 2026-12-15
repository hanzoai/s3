package s3server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/hanzoai/ha"
	"github.com/hanzoai/ha/kine"
	"github.com/hanzoai/ha/lease"
	"github.com/hanzoai/ha/quasarha"
	"github.com/hanzoai/ha/topology"
	etcdpb "go.etcd.io/etcd/api/v3/etcdserverpb"
	mvccpb "go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"

	"hanzo.ai/s3/s3/pb"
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
	if coords[newWriterIdx].IsWriter() {
		t.Fatal("writer must step down immediately (fail-closed) when :2379 quorum is lost")
	}
	if _, _, err := coords[newWriterIdx].AllocateVolumeId(1); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("AllocateVolumeId during quorum loss = %v, want ErrNotWriter", err)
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

	masters := []pb.ServerAddress{"10.0.0.19:9333", "10.0.0.235:9333"}
	m0, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:      newQuasarTestTopology(),
		Self:      masters[0],
		Peers:     masters,
		Store:     qStore,
		LeaseTTL:  8 * time.Second,
		Authority: auth,
		Now:       nowFn,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator m0: %v", err)
	}
	defer m0.Stop()

	m1, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:      newQuasarTestTopology(),
		Self:      masters[1],
		Peers:     masters,
		Store:     qStore,
		LeaseTTL:  8 * time.Second,
		Authority: auth,
		Now:       nowFn,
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

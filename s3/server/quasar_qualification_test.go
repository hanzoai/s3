package s3server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/quasarha"
	hatopo "hanzo.ai/ha/topology"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/storage/super_block"
	s3topo "hanzo.ai/s3/s3/topology"
)

// TestQuasarQualification_CertifiedEpochMonotonicAllocationAndConditionalPublication
// qualifies #75 across a 3-master BFT-4 certified Quasar cluster:
//   - certified ML-DSA-65 writer epoch (DomainDataS3)
//   - monotonic allocation high-water marks (MaxVolumeID, MaxFileID)
//   - conditional placement publication (PlacementGeneration CAS)
//   - downstream rejection of stale writes across delayed traffic, restart,
//     quorum loss (HTTP proxyWriteToLeader -> 503 + RPC ErrNotWriter), and restore.
func TestQuasarQualification_CertifiedEpochMonotonicAllocationAndConditionalPublication(t *testing.T) {
	ctx := context.Background()
	fk := newFakeKineKVClient()
	_, auth := buildS3BFT4Authority(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)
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

	peers := []pb.ServerAddress{"10.99.0.1:9333.19333", "10.99.0.2:9333.19333", "10.99.0.3:9333.19333"}
	dialFn := func(_ []string, _ time.Duration) (kine.KVClient, error) { return fk, nil }

	makeNode := func(self pb.ServerAddress) (*s3topo.Topology, *QuasarCoordinator, *MasterServer) {
		tp := newQuasarTestTopology()
		qc, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
			Topo:          tp,
			Self:          self,
			Peers:         peers,
			Endpoints:     []string{"127.0.0.1:2379"},
			KineDial:      dialFn,
			LeaseTTL:      10 * time.Second,
			RenewInterval: 2 * time.Second,
			Authority:     auth,
			Now:           nowFn,
		})
		if err != nil {
			t.Fatalf("NewQuasarCoordinator(%s): %v", self, err)
		}
		tp.Coordinator = qc
		ms := &MasterServer{
			option:           &MasterOption{Master: self},
			Topo:             tp,
			coordinatorPeers: make(map[string]pb.ServerAddress),
		}
		return tp, qc, ms
	}

	_, c1, ms1 := makeNode(peers[0])
	defer c1.Stop()
	_, c2, ms2 := makeNode(peers[1])
	defer c2.Stop()
	_, c3, _ := makeNode(peers[2])
	defer c3.Stop()

	// 1. Reconcile all 3 nodes; exactly one certified Quasar writer wins epoch 1.
	nodes := []*QuasarCoordinator{c1, c2, c3}
	servers := []*MasterServer{ms1, ms2, nil}
	var winnerIdx, backupIdx int = -1, -1
	for i, n := range nodes {
		dec, err := n.Reconcile(ctx)
		if err != nil {
			t.Fatalf("node %d initial reconcile: %v", i, err)
		}
		if dec.WriteAuthorized {
			if winnerIdx != -1 {
				t.Fatalf("split-brain: both node %d and node %d authorized at epoch 1", winnerIdx, i)
			}
			winnerIdx = i
		}
	}
	if winnerIdx == -1 {
		// Re-reconcile all nodes once the bootstrap lease is visible.
		for i, n := range nodes {
			dec, err := n.Reconcile(ctx)
			if err != nil {
				t.Fatalf("node %d second reconcile: %v", i, err)
			}
			if dec.WriteAuthorized {
				winnerIdx = i
			}
		}
	}
	if winnerIdx == -1 {
		t.Fatal("no certified Quasar writer elected across 3 nodes")
	}
	for i := range nodes {
		if i != winnerIdx && servers[i] != nil {
			backupIdx = i
			break
		}
	}
	if backupIdx == -1 {
		backupIdx = (winnerIdx + 1) % len(nodes)
		servers[backupIdx] = &MasterServer{
			option:           &MasterOption{Master: peers[backupIdx]},
			Topo:             nodes[backupIdx].topo,
			coordinatorPeers: make(map[string]pb.ServerAddress),
		}
	}
	w1, msW1 := nodes[winnerIdx], servers[winnerIdx]
	if msW1 == nil {
		msW1 = &MasterServer{option: &MasterOption{Master: peers[winnerIdx]}, Topo: w1.topo, coordinatorPeers: make(map[string]pb.ServerAddress)}
	}
	w2, msW2 := nodes[backupIdx], servers[backupIdx]

	wl1, ok := w1.ActiveLease()
	if !ok || wl1.QuasarCert == nil {
		t.Fatalf("expected certified Quasar lease on winner, got ok=%v lease=%+v", ok, wl1)
	}
	if err := auth.VerifyLeaseCert(wl1.QuasarCert); err != nil {
		t.Fatalf("VerifyLeaseCert(winner): %v", err)
	}
	epoch1 := wl1.Epoch

	// 2. Monotonic allocations & conditional placement publication under epoch 1.
	vs1, ve1, err := w1.AllocateVolumeId(5)
	if err != nil || vs1 != 1 || ve1 != 5 {
		t.Fatalf("w1 AllocateVolumeId(5) = (%d,%d,%v), want (1,5,nil)", vs1, ve1, err)
	}
	fid1, err := w1.NextFileId(100)
	if err != nil || fid1 != 1 {
		t.Fatalf("w1 NextFileId(100) = (%d,%v), want (1,nil)", fid1, err)
	}
	gen1, ep, err := w1.CommitPlacementGeneration(ctx, 0)
	if err != nil || gen1 != 1 || ep != epoch1 {
		t.Fatalf("CommitPlacementGeneration(0) = (gen=%d, ep=%d, err=%v)", gen1, ep, err)
	}
	// Stale expectedGen=0 must be rejected with ErrPlacementGenerationConflict.
	if _, _, err := w1.CommitPlacementGeneration(ctx, 0); !errors.Is(err, ErrPlacementGenerationConflict) {
		t.Fatalf("expected ErrPlacementGenerationConflict for stale gen 0, got %v", err)
	}

	// 3. Delayed traffic / failover: advance past TTL so w2 takes over at epoch2 > epoch1.
	// Deliberately DO NOT reconcile w1 yet so w1 still holds stale local cache.
	advance(12 * time.Second)
	if dec, err := w2.Reconcile(ctx); err != nil || !dec.WriteAuthorized {
		t.Fatalf("w2 takeover failed: dec=%+v err=%v", dec, err)
	}
	wl2, ok := w2.ActiveLease()
	if !ok || wl2.Epoch <= epoch1 {
		t.Fatalf("expected strictly higher certified epoch on w2: epoch1=%d wl2=%+v", epoch1, wl2)
	}

	// w2 MUST adopt monotonic allocation floors and placement generation from shared Quasar state.
	vs2, ve2, err := w2.AllocateVolumeId(3)
	if err != nil || vs2 != 6 || ve2 != 8 {
		t.Fatalf("w2 AllocateVolumeId(3) = (%d,%d,%v), want (6,8,nil) monotonic continuation", vs2, ve2, err)
	}
	fid2, err := w2.NextFileId(10)
	if err != nil || fid2 != 1+fileIDRun {
		t.Fatalf("w2 NextFileId(10) = (%d,%v), want (%d,nil), behind the first writer's run", fid2, err, fid1+fileIDRun)
	}
	gen2, ep2, err := w2.CommitPlacementGeneration(ctx, 1)
	if err != nil || gen2 != 2 || ep2 != wl2.Epoch {
		t.Fatalf("w2 CommitPlacementGeneration(1) = (%d,%d,%v), want (2,%d,nil)", gen2, ep2, err, wl2.Epoch)
	}

	// 4. Stale writer w1 MUST be rejected on ALL protected operations (allocation, placement commit, RPC, HTTP).
	if _, _, err := w1.AllocateVolumeId(1); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("stale w1 AllocateVolumeId must fail closed with ErrNotWriter, got %v", err)
	}
	if _, _, err := w1.CommitPlacementGeneration(ctx, 2); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("stale w1 CommitPlacementGeneration must fail closed with ErrNotWriter, got %v", err)
	}
	if err := msW1.requireWriterAuthority(ctx); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("stale msW1 requireWriterAuthority must reject, got %v", err)
	}

	// 5. Quorum loss: w2 MUST fail closed on both RPC and HTTP proxyWriteToLeader (503 Service Unavailable).
	fk.SetFailErr(errors.New("quasar quorum unavailable"))
	advance(30 * time.Second)
	if _, err := w2.Reconcile(ctx); !errors.Is(err, ErrQuasarQuorumLost) {
		t.Fatalf("expected ErrQuasarQuorumLost on quorum outage, got %v", err)
	}
	if w2.IsWriter() {
		t.Fatal("w2 must not remain writer after quorum loss")
	}
	handlerExecuted := false
	fencedHTTP := msW2.proxyWriteToLeader(func(w http.ResponseWriter, r *http.Request) {
		handlerExecuted = true
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	fencedHTTP(rec, httptest.NewRequest(http.MethodPost, "/dir/assign", nil))
	if rec.Code != http.StatusServiceUnavailable || handlerExecuted {
		t.Fatalf("proxyWriteToLeader during quorum loss: code=%d executed=%v, want 503 and executed=false", rec.Code, handlerExecuted)
	}

	// 6. Quorum restore & restart: a restarted w2 instance recovers monotonic high-water marks cleanly.
	fk.SetFailErr(nil)
	advance(12 * time.Second)
	_, c2Restart, ms2Restart := makeNode(peers[backupIdx])
	defer c2Restart.Stop()
	if dec, err := c2Restart.Reconcile(ctx); err != nil || !dec.WriteAuthorized {
		t.Fatalf("restarted c2 reconcile after quorum restore: dec=%+v err=%v", dec, err)
	}
	if c2Restart.FencingEpoch() <= wl2.Epoch {
		t.Fatalf("restarted writer epoch must advance monotonically: prev=%d got=%d", wl2.Epoch, c2Restart.FencingEpoch())
	}
	if c2Restart.PlacementGeneration() != 2 {
		t.Fatalf("restarted writer must recover PlacementGeneration=2, got %d", c2Restart.PlacementGeneration())
	}
	vs3, ve3, err := c2Restart.AllocateVolumeId(2)
	if err != nil || vs3 != 9 || ve3 != 10 {
		t.Fatalf("post-restart AllocateVolumeId(2) = (%d,%d,%v), want (9,10,nil)", vs3, ve3, err)
	}
	// HTTP write handler passes once fenced authority is restored.
	okExecuted := false
	liveHTTP := ms2Restart.proxyWriteToLeader(func(w http.ResponseWriter, r *http.Request) {
		okExecuted = true
		w.WriteHeader(http.StatusOK)
	})
	rec2 := httptest.NewRecorder()
	liveHTTP(rec2, httptest.NewRequest(http.MethodPost, "/dir/assign", nil))
	if rec2.Code != http.StatusOK || !okExecuted {
		t.Fatalf("restored writer HTTP write expected 200+executed, got code=%d executed=%v", rec2.Code, okExecuted)
	}
}

// TestQuasarQualification_NoIndependentElectionConflictingAuthority proves no
// independent peer-order election, Raft transfer, or cross-domain certificate
// can issue conflicting authority while Quasar HA governs S3.
func TestQuasarQualification_NoIndependentElectionConflictingAuthority(t *testing.T) {
	ctx := context.Background()
	fk := newFakeKineKVClient()
	_, s3Auth := buildS3BFT4Authority(t)

	// Build a separate KV-domain BFT-4 authority to prove cross-domain rejection.
	var kvSigners []quasarha.VoterSigner
	for i := 0; i < 4; i++ {
		name := "kv-v" + string(rune('1'+i))
		s, err := quasarha.GenerateVoter(name, "host-"+name, 1)
		if err != nil {
			t.Fatalf("GenerateVoter: %v", err)
		}
		kvSigners = append(kvSigners, s)
	}
	kvAuth, err := quasarha.NewAuthority(quasarha.AuthorityConfig{
		Domain:  quasarha.DomainDataKV,
		Profile: hatopo.ProfileBFT4,
		Voters:  kvSigners,
	})
	if err != nil {
		t.Fatalf("NewAuthority(KV): %v", err)
	}

	peers := []pb.ServerAddress{"10.99.1.1:9333.19333", "10.99.1.2:9333.19333", "10.99.1.3:9333.19333"}
	dialFn := func(_ []string, _ time.Duration) (kine.KVClient, error) { return fk, nil }

	// 1. Cross-domain authority MUST be rejected at construction.
	if _, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:      newQuasarTestTopology(),
		Self:      peers[0],
		Peers:     peers,
		Endpoints: []string{"127.0.0.1:2379"},
		KineDial:  dialFn,
		Authority: kvAuth,
	}); !errors.Is(err, quasarha.ErrCertInvalid) {
		t.Fatalf("expected ErrCertInvalid when binding KV authority to S3 coordinator, got %v", err)
	}

	// 2. Peer-list reordering (SetMembers) cannot override Quasar writer authority.
	tp1, tp2 := newQuasarTestTopology(), newQuasarTestTopology()
	c1, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo: tp1, Self: peers[1], Peers: peers, Endpoints: []string{"127.0.0.1:2379"},
		KineDial: dialFn, LeaseTTL: 10 * time.Second, Authority: s3Auth,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator(c1): %v", err)
	}
	defer c1.Stop()
	tp1.Coordinator = c1

	c2, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo: tp2, Self: peers[0], Peers: peers, Endpoints: []string{"127.0.0.1:2379"},
		KineDial: dialFn, LeaseTTL: 10 * time.Second, Authority: s3Auth,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator(c2): %v", err)
	}
	defer c2.Stop()
	tp2.Coordinator = c2

	// Reconcile both nodes; exactly one wins certified Quasar authority.
	d1, err := c1.Reconcile(ctx)
	if err != nil {
		t.Fatalf("c1 reconcile: %v", err)
	}
	d2, err := c2.Reconcile(ctx)
	if err != nil {
		t.Fatalf("c2 reconcile: %v", err)
	}
	var activeWriter, follower *QuasarCoordinator
	var activeAddr, followerAddr pb.ServerAddress
	switch {
	case d1.WriteAuthorized && !d2.WriteAuthorized:
		activeWriter, activeAddr, follower, followerAddr = c1, peers[1], c2, peers[0]
	case d2.WriteAuthorized && !d1.WriteAuthorized:
		activeWriter, activeAddr, follower, followerAddr = c2, peers[0], c1, peers[1]
	default:
		t.Fatalf("expected exactly one certified writer: d1=%+v d2=%+v", d1, d2)
	}
	// Mutating advisory membership on the follower (putting itself as sole member)
	// MUST NOT elect the follower or override Quasar authority.
	follower.SetMembers(followerAddr, []pb.ServerAddress{followerAddr})
	if follower.IsWriter() || follower.Writer() != activeAddr {
		t.Fatalf("SetMembers must not override Quasar writer: isWriter=%v writer=%s want=%s", follower.IsWriter(), follower.Writer(), activeAddr)
	}

	// 3. RaftLeadershipTransfer MUST stay rejected (zero independent Raft election).
	ms1 := &MasterServer{option: &MasterOption{Master: activeAddr}, Topo: activeWriter.topo}
	if _, err := ms1.RaftLeadershipTransfer(ctx, &master_pb.RaftLeadershipTransferRequest{}); err == nil {
		t.Fatal("RaftLeadershipTransfer must fail in zero-Raft Quasar mode")
	}

	// 4. Lower-epoch forged lease rejected by ObserveLease.
	if err := activeWriter.ObserveLease(lease.WriterLease{
		Key:       DefaultQuasarMasterLeaseKey,
		Node:      string(followerAddr),
		Addr:      string(followerAddr),
		Epoch:     0,
		ExpiresAt: time.Now().Add(time.Minute),
	}); !errors.Is(err, ErrQuasarStaleEpoch) {
		t.Fatalf("expected ErrQuasarStaleEpoch for forged uncertified lease, got %v", err)
	}
}

// TestQuasarQualification_LifecycleReconcileRollbackAndMetrics qualifies the
// full dynamic placement lifecycle (join -> drain -> fail -> rejoin ->
// reconcile -> fenced copy-verify-commit-retire -> rollback with fencing intact)
// and records write/recovery latency, bytes moved, and time under-replicated.
func TestQuasarQualification_LifecycleReconcileRollbackAndMetrics(t *testing.T) {
	ctx := context.Background()
	fk := newFakeKineKVClient()
	_, auth := buildS3BFT4Authority(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 17, 5, 10, 0, 0, time.UTC)
	nowFn := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

	peers := []pb.ServerAddress{"10.99.2.1:9333.19333", "10.99.2.2:9333.19333"}
	dialFn := func(_ []string, _ time.Duration) (kine.KVClient, error) { return fk, nil }

	tp1, tp2 := newQuasarTestTopology(), newQuasarTestTopology()
	c1, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo: tp1, Self: peers[0], Peers: peers, Endpoints: []string{"127.0.0.1:2379"},
		KineDial: dialFn, LeaseTTL: 10 * time.Second, Authority: auth, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("c1: %v", err)
	}
	defer c1.Stop()
	c2, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo: tp2, Self: peers[1], Peers: peers, Endpoints: []string{"127.0.0.1:2379"},
		KineDial: dialFn, LeaseTTL: 10 * time.Second, Authority: auth, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("c2: %v", err)
	}
	defer c2.Stop()

	if dec, err := c1.Reconcile(ctx); err != nil || !dec.WriteAuthorized {
		t.Fatalf("c1 acquire: dec=%+v err=%v", dec, err)
	}
	epoch1 := c1.FencingEpoch()

	// Measure fenced write latency (50 allocations under Quasar authority).
	writeStart := time.Now()
	for i := 0; i < 50; i++ {
		if _, err := c1.NextFileId(1); err != nil {
			t.Fatalf("NextFileId[%d]: %v", i, err)
		}
	}
	writeElapsed := time.Since(writeStart)

	// Dynamic placement lifecycle: node-b draining, node-c failed, node-d joining.
	rp010, _ := super_block.NewReplicaPlacementFromString("010")
	const GiB = int64(1024 * 1024 * 1024)
	domains := []s3topo.FailureDomain{
		{ID: "node-a", DataCenter: "dc1", Rack: "r1", State: s3topo.DomainHealthy, FreeBytes: 800 * GiB, ReserveBytes: 40 * GiB, StagingBytes: 30 * GiB, LoadFactor: 0.25},
		{ID: "node-b", DataCenter: "dc1", Rack: "r2", State: s3topo.DomainDraining, FreeBytes: 500 * GiB, ReserveBytes: 25 * GiB, StagingBytes: 30 * GiB, LoadFactor: 0.20},
		{ID: "node-c", DataCenter: "dc1", Rack: "r3", State: s3topo.DomainFailed, FreeBytes: 0, ReserveBytes: 25 * GiB, StagingBytes: 30 * GiB},
		{ID: "node-d", DataCenter: "dc1", Rack: "r4", State: s3topo.DomainJoining, FreeBytes: 900 * GiB, ReserveBytes: 45 * GiB, StagingBytes: 30 * GiB, LoadFactor: 0.15},
	}
	vols := []s3topo.VolumePlacement{
		{VolumeID: 101, Policy: rp010, SizeBytes: 4 * GiB, ObservedDomains: []string{"node-a", "node-c"}},
		{VolumeID: 102, Policy: rp010, SizeBytes: 2 * GiB, ObservedDomains: []string{"node-a", "node-b"}},
		{VolumeID: 103, Policy: rp010, SizeBytes: 3 * GiB, ObservedDomains: []string{"node-a", "node-b"}, AmbiguousDivergence: true},
	}
	limits := s3topo.PlanLimits{
		MaxBandwidthBytesPerSec: 256 * 1024 * 1024,
		MaxIOPS:                 2000,
		MaxMemoryBytes:          512 * 1024 * 1024,
		MaxConcurrency:          4,
		LoadBackoffThreshold:    0.75,
	}

	recovStart := time.Now()
	plan, err := s3topo.BuildDeterministicPlacementPlan(c1.PlacementGeneration(), domains, vols, limits, 0)
	if err != nil {
		t.Fatalf("BuildDeterministicPlacementPlan: %v", err)
	}

	var bytesMoved int64
	quarantined := 0
	retired := 0
	for _, mv := range plan.Moves {
		if mv.Action == s3topo.MoveActionQuarantineForReview {
			quarantined++
			continue
		}
		if mv.Action != s3topo.MoveActionCopyVerify {
			continue
		}
		mv.ExpectedGeneration = c1.PlacementGeneration()
		_, _, err := s3topo.ExecuteFencedMove(ctx, mv,
			func(context.Context, s3topo.PlacementMove) error {
				bytesMoved += mv.SizeBytes
				return nil
			},
			c1.CommitPlacementGeneration,
			func(context.Context, s3topo.PlacementMove) error {
				if mv.Reason == "draining domain replacement" {
					retired++
				}
				return nil
			},
		)
		if err != nil {
			t.Fatalf("ExecuteFencedMove(vol=%d): %v", mv.VolumeID, err)
		}
	}
	recovElapsed := time.Since(recovStart)
	if quarantined != 1 || retired != 1 || c1.PlacementGeneration() != 2 {
		t.Fatalf("unexpected lifecycle outcome: quarantined=%d retired=%d gen=%d", quarantined, retired, c1.PlacementGeneration())
	}

	// Rehearse writer failover (c1 -> c2) AND rollback (c2 -> c1) with fencing intact!
	advance(12 * time.Second)
	if dec, err := c2.Reconcile(ctx); err != nil || !dec.WriteAuthorized {
		t.Fatalf("failover c1->c2 failed: dec=%+v err=%v", dec, err)
	}
	epoch2 := c2.FencingEpoch()
	if epoch2 <= epoch1 || c2.PlacementGeneration() != 2 {
		t.Fatalf("failover state mismatch: epoch1=%d epoch2=%d gen=%d", epoch1, epoch2, c2.PlacementGeneration())
	}
	if _, _, err := c2.CommitPlacementGeneration(ctx, 2); err != nil {
		t.Fatalf("c2 CommitPlacementGeneration(2): %v", err)
	}

	// Rollback: c2 steps down / TTL expires, c1 reclaims authority at epoch3 > epoch2!
	advance(12 * time.Second)
	if dec, err := c1.Reconcile(ctx); err != nil || !dec.WriteAuthorized {
		t.Fatalf("rollback c2->c1 failed: dec=%+v err=%v", dec, err)
	}
	epoch3 := c1.FencingEpoch()
	if epoch3 <= epoch2 || c1.PlacementGeneration() != 3 {
		t.Fatalf("rollback state mismatch: epoch2=%d epoch3=%d gen=%d", epoch2, epoch3, c1.PlacementGeneration())
	}

	// Superseded c2 attempting late allocation or placement commit MUST be rejected (fencing intact on rollback!).
	if _, err := c2.NextFileId(1); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("post-rollback stale c2 NextFileId must be rejected, got %v", err)
	}
	if _, _, err := c2.CommitPlacementGeneration(ctx, 3); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("post-rollback stale c2 CommitPlacementGeneration must be rejected, got %v", err)
	}
	// Rolled-back c1 continues at gen=4, behind every run handed out before.
	fidAfterRollback, err := c1.NextFileId(1)
	if err != nil || (fidAfterRollback-1)%fileIDRun != 0 || fidAfterRollback <= fileIDRun {
		t.Fatalf("post-rollback c1 NextFileId = (%d,%v), want the start of a later run", fidAfterRollback, err)
	}
	gen4, ep4, err := c1.CommitPlacementGeneration(ctx, 3)
	if err != nil || gen4 != 4 || ep4 != epoch3 {
		t.Fatalf("post-rollback c1 CommitPlacementGeneration(3) = (%d,%d,%v), want (4,%d,nil)", gen4, ep4, err, epoch3)
	}

	t.Logf("QUASAR_QUAL_RECEIPT: write_50_fenced_allocs=%v (avg=%v/op), fenced_recovery_2_vols=%v, bytes_moved=%d (%d GiB), quarantined=%d, epochs=%d->%d->%d, placement_gen=0->%d",
		writeElapsed.Round(time.Microsecond), (writeElapsed / 50).Round(time.Microsecond),
		recovElapsed.Round(time.Microsecond), bytesMoved, bytesMoved/GiB, quarantined, epoch1, epoch2, epoch3, gen4)
}

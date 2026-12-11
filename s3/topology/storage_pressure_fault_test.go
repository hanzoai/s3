package topology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/types"
	"hanzo.ai/s3/s3/util"
)

func newTestStoreWithVolume(t *testing.T, vid needle.VolumeId) *storage.Store {
	return newTestStoreWithVolumeReplica(t, vid, "001", util.MinFreeSpace{Type: util.AsPercent, Percent: 1})
}

func newTestStoreWithVolumeReplica(t *testing.T, vid needle.VolumeId, replicaPlacement string, minFree util.MinFreeSpace) *storage.Store {
	t.Helper()
	dir := t.TempDir()
	s := storage.NewStore(
		pb.DialOption{},
		"127.0.0.1", 18080, 28080,
		"http://127.0.0.1:18080", "test-store",
		[]string{dir},
		[]int32{16},
		[]util.MinFreeSpace{minFree},
		"",
		storage.NeedleMapInMemory,
		[]types.DiskType{types.HardDriveType},
		nil,
		3,
		stats.DefaultDiskIOProbeConfig(),
	)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-s.NewVolumesChan:
			case <-s.NewEcShardsChan:
			case <-s.DeletedVolumesChan:
			case <-s.DeletedEcShardsChan:
			case <-s.StateUpdateChan:
			case <-done:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		s.Close()
	})
	if err := s.AddVolume(vid, "", storage.NeedleMapInMemory, replicaPlacement, "", 0, needle.Version3, 0, types.HardDriveType, 0); err != nil {
		t.Fatalf("AddVolume(%d, %s): %v", vid, replicaPlacement, err)
	}
	return s
}

// TestStoragePressureBreakerFaultInjection reproduces the production read-only
// replica cascade against a real storage.Store and httptest replica server,
// proving peer RPCs, local orphan writes, and goroutines remain bounded across
// outage and recovery.
func TestStoragePressureBreakerFaultInjection(t *testing.T) {
	const vid = needle.VolumeId(1695)
	s := newTestStoreWithVolume(t, vid)

	var (
		failWrites atomic.Bool
		peerHits   atomic.Int64
	)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if failWrites.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": fmt.Sprintf("failed to write to local disk: volume %d is read only", vid),
			})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 11})
	}))
	defer peer.Close()

	peerURL, err := url.Parse(peer.URL)
	if err != nil {
		t.Fatalf("parse peer URL: %v", err)
	}
	remoteLocs := []operation.Location{{Url: peerURL.Host}}

	var clockMu sync.Mutex
	now := time.Unix(1700000000, 0)
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	breaker := NewReplicaBreaker(ReplicaBreakerConfig{
		BaseCooldown: 2 * time.Second,
		MaxCooldown:  16 * time.Second,
		JitterRatio:  0,
		LogInterval:  10 * time.Second,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	})

	writeOne := func(id uint64) error {
		n := &needle.Needle{
			Id:       types.NeedleId(id),
			Cookie:   types.Cookie(0xdeadbeef),
			Data:     []byte("hello-world"),
			DataSize: 11,
			Name:     []byte(fmt.Sprintf("k-%d", id)),
		}
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:18080/%d,%x", vid, id), nil)
		_, err := replicatedWriteWithLocations(context.Background(), s, remoteLocs, vid, n, req, "", breaker)
		return err
	}

	// Phase 1: Healthy writes replicate normally.
	for i := uint64(1); i <= 10; i++ {
		if err := writeOne(i); err != nil {
			t.Fatalf("healthy write %d failed: %v", i, err)
		}
	}
	if hits := peerHits.Load(); hits != 10 {
		t.Fatalf("expected 10 peer hits in healthy phase, got %d", hits)
	}

	vol := s.GetVolume(vid)
	if vol == nil {
		t.Fatalf("expected volume %d on store", vid)
	}
	localBeforeOutage := vol.FileCount()
	liveBeforeOutage := vol.FileCount() - vol.DeletedCount()

	// Phase 2: Inject storage-pressure failure on replica.
	failWrites.Store(true)
	peerHits.Store(0)
	goroutinesBefore := runtime.NumGoroutine()

	const burstWrites = 250
	for i := uint64(100); i < 100+burstWrites; i++ {
		err := writeOne(i)
		if err == nil {
			t.Fatalf("expected error during read-only replica outage on write %d", i)
		}
		if i > 100 && !errors.As(err, new(*ErrReplicaBreakerOpen)) {
			t.Fatalf("expected write %d to short-circuit on open breaker, got: %v", i, err)
		}
	}

	if hits := peerHits.Load(); hits != 1 {
		t.Fatalf("expected exactly 1 peer RPC to trip breaker across %d outage writes, got %d", burstWrites, hits)
	}
	// Only the very first write (before breaker opened) touched local volume,
	// and its orphan needle was immediately tombstoned -> ZERO live orphans!
	if delta := vol.FileCount() - localBeforeOutage; delta > 1 {
		t.Fatalf("expected <=1 local needle append while peer was broken, got %d", delta)
	}
	if liveAfterOutage := vol.FileCount() - vol.DeletedCount(); liveAfterOutage != liveBeforeOutage {
		t.Fatalf("expected 0 live orphan needles after failed replica write, got live=%d (before=%d)", liveAfterOutage, liveBeforeOutage)
	}

	// Phase 3: Advance past cooldown while still failing -> single half-open probe trips backoff to 4s.
	advance(2100 * time.Millisecond)
	for i := uint64(400); i < 450; i++ {
		if err := writeOne(i); err == nil {
			t.Fatalf("expected failure during extended outage on write %d", i)
		}
	}
	if hits := peerHits.Load(); hits != 2 {
		t.Fatalf("expected exactly 1 additional half-open probe after cooldown (total 2), got %d", hits)
	}
	if liveAfterProbe := vol.FileCount() - vol.DeletedCount(); liveAfterProbe != liveBeforeOutage {
		t.Fatalf("expected 0 live orphan needles after failed half-open probe, got live=%d (before=%d)", liveAfterProbe, liveBeforeOutage)
	}

	// Phase 4: Recover peer disk space and advance past 4s cooldown -> 100% recovery.
	failWrites.Store(false)
	advance(4100 * time.Millisecond)
	peerHits.Store(0)
	for i := uint64(500); i < 525; i++ {
		if err := writeOne(i); err != nil {
			t.Fatalf("post-recovery write %d failed: %v", i, err)
		}
	}
	if hits := peerHits.Load(); hits != 25 {
		t.Fatalf("expected all 25 post-recovery writes to replicate to peer, got %d", hits)
	}

	// Check goroutines stayed bounded across fault + recovery.
	if deltaG := runtime.NumGoroutine() - goroutinesBefore; deltaG > 8 {
		t.Fatalf("goroutine growth leaked during outage/recovery: delta=%d", deltaG)
	}
}

// TestDurabilityThresholdFailsClosedBelowQuorum proves that replicatedWriteWithLocations
// NEVER acknowledges a write when available healthy replicas fall below the
// volume's required replication factor (missing peers, duplicate peer URLs,
// non-local volume with zero peers, or a tripped circuit breaker on any required peer).
func TestDurabilityThresholdFailsClosedBelowQuorum(t *testing.T) {
	const vid = needle.VolumeId(2101)
	// "002" => copyCount = 3 (1 local + 2 distinct remote replicas required).
	s := newTestStoreWithVolumeReplica(t, vid, "002", util.MinFreeSpace{Type: util.AsPercent, Percent: 1})
	vol := s.GetVolume(vid)

	var peer1Hits, peer2Hits atomic.Int64
	peer1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer1Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 7})
	}))
	defer peer1.Close()

	var peer2Fail atomic.Bool
	peer2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if peer2Fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": fmt.Sprintf("failed to write to local disk: volume %d is read only", vid),
			})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 7})
	}))
	defer peer2.Close()

	p1URL, _ := url.Parse(peer1.URL)
	p2URL, _ := url.Parse(peer2.URL)

	var clockMu sync.Mutex
	now := time.Unix(1700000000, 0)
	breaker := NewReplicaBreaker(ReplicaBreakerConfig{
		BaseCooldown: 2 * time.Second,
		MaxCooldown:  16 * time.Second,
		JitterRatio:  0,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	})

	makeReq := func(id uint64) (*needle.Needle, *http.Request) {
		n := &needle.Needle{
			Id:       types.NeedleId(id),
			Cookie:   types.Cookie(0xcafebabe),
			Data:     []byte("quorum!"),
			DataSize: 7,
			Name:     []byte(fmt.Sprintf("q-%d", id)),
		}
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:18080/%d,%x", vid, id), nil)
		return n, req
	}

	// Case 1: 0 remote replicas for copyCount=3 -> fail closed before local write.
	n, req := makeReq(1)
	if _, err := replicatedWriteWithLocations(context.Background(), s, nil, vid, n, req, "", breaker); err == nil || !strings.Contains(err.Error(), "durability threshold not met") {
		t.Fatalf("expected durability threshold error with 0 remote replicas, got: %v", err)
	}
	if vol.FileCount() != 0 {
		t.Fatalf("expected 0 local writes when quorum unmet, got %d", vol.FileCount())
	}

	// Case 2: Only 1 remote replica (or 2 duplicates of the same URL) for copyCount=3 -> fail closed!
	dupLocs := []operation.Location{{Url: p1URL.Host}, {Url: p1URL.Host}}
	n, req = makeReq(2)
	if _, err := replicatedWriteWithLocations(context.Background(), s, dupLocs, vid, n, req, "", breaker); err == nil || !strings.Contains(err.Error(), "durability threshold not met") {
		t.Fatalf("expected durability threshold error with duplicate remote replicas, got: %v", err)
	}
	if vol.FileCount() != 0 || peer1Hits.Load() != 0 {
		t.Fatalf("expected 0 local writes and 0 peer hits on duplicate-peer quorum shortfall, got local=%d peer1=%d", vol.FileCount(), peer1Hits.Load())
	}

	// Case 3: Proxy write for non-local volume with 0 remote replicas -> fail closed (never silent nil!).
	n, req = makeReq(3)
	if _, err := replicatedWriteWithLocations(context.Background(), s, nil, needle.VolumeId(9999), n, req, "", breaker); err == nil || !strings.Contains(err.Error(), "durability threshold not met") {
		t.Fatalf("expected durability threshold error for non-local volume with 0 remotes, got: %v", err)
	}

	// Case 4: Tripped breaker on peer 2 MUST fail closed (never skip peer 2 and ack with 2/3 copies!).
	twoPeers := []operation.Location{{Url: p1URL.Host}, {Url: p2URL.Host}}
	peer2Fail.Store(true)
	n, req = makeReq(4)
	if _, err := replicatedWriteWithLocations(context.Background(), s, twoPeers, vid, n, req, "", breaker); err == nil {
		t.Fatal("expected write 4 to fail when peer 2 is read-only")
	}
	// Now peer 2's breaker is OPEN. Subsequent writes must fail closed BEFORE local write AND BEFORE hitting healthy peer 1!
	peer1Before := peer1Hits.Load()
	peer2Before := peer2Hits.Load()
	fileCountBefore := vol.FileCount()

	for i := uint64(5); i <= 25; i++ {
		n, req = makeReq(i)
		_, err := replicatedWriteWithLocations(context.Background(), s, twoPeers, vid, n, req, "", breaker)
		if !errors.As(err, new(*ErrReplicaBreakerOpen)) {
			t.Fatalf("write %d: expected ErrReplicaBreakerOpen fail-closed, got: %v", i, err)
		}
	}
	if peer1Hits.Load() != peer1Before || peer2Hits.Load() != peer2Before || vol.FileCount() != fileCountBefore {
		t.Fatalf("breaker-open writes must not hit peers or write local disk: peer1=%d->%d peer2=%d->%d local=%d->%d",
			peer1Before, peer1Hits.Load(), peer2Before, peer2Hits.Load(), fileCountBefore, vol.FileCount())
	}

	// Case 5: Peer 2 recovers and cooldown elapses -> 3/3 writes succeed again!
	peer2Fail.Store(false)
	clockMu.Lock()
	now = now.Add(3 * time.Second)
	clockMu.Unlock()
	n, req = makeReq(30)
	if _, err := replicatedWriteWithLocations(context.Background(), s, twoPeers, vid, n, req, "", breaker); err != nil {
		t.Fatalf("expected post-recovery write 30 to succeed across 3/3 copies, got: %v", err)
	}
	if !vol.HasNeedle(types.NeedleId(30)) {
		t.Fatal("expected committed needle 30 to exist locally after recovery")
	}
}

// TestPartialWriteCleansUpLocalAndRemoteOrphanNeedles verifies that when a
// 3-copy write succeeds locally and on peer 1, but fails on peer 2, the write
// fails closed, the local orphan needle is tombstoned, peer 1 receives an
// orphan DELETE, and previously committed needles are never clobbered.
func TestPartialWriteCleansUpLocalAndRemoteOrphanNeedles(t *testing.T) {
	const vid = needle.VolumeId(2102)
	s := newTestStoreWithVolumeReplica(t, vid, "002", util.MinFreeSpace{Type: util.AsPercent, Percent: 1})
	vol := s.GetVolume(vid)

	var (
		mu              sync.Mutex
		peer1Posts      []string
		peer1Deletes    []string
		peer2ShouldFail atomic.Bool
	)
	peer1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Method == http.MethodPost {
			peer1Posts = append(peer1Posts, r.URL.Path)
		} else if r.Method == http.MethodDelete {
			peer1Deletes = append(peer1Deletes, r.URL.Path)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 10})
	}))
	defer peer1.Close()

	peer2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer2ShouldFail.Load() {
			// Delay slightly so peer 1 finishes its POST first, producing a true partial write.
			time.Sleep(40 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": fmt.Sprintf("failed to write to local disk: volume %d is read only", vid),
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 10})
	}))
	defer peer2.Close()

	p1URL, _ := url.Parse(peer1.URL)
	p2URL, _ := url.Parse(peer2.URL)
	locs := []operation.Location{{Url: p1URL.Host}, {Url: p2URL.Host}}
	breaker := NewReplicaBreaker(ReplicaBreakerConfig{BaseCooldown: 2 * time.Second, JitterRatio: 0})

	// Commit needle 1 cleanly across all 3 copies.
	n1Data := []byte("0123456789")
	n1 := &needle.Needle{
		Id: types.NeedleId(1), Cookie: types.Cookie(0x11111111),
		Data: n1Data, DataSize: uint32(len(n1Data)), Checksum: needle.NewCRC(n1Data), Name: []byte("ok"),
	}
	req1, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:18080/%d,1", vid), nil)
	if _, err := replicatedWriteWithLocations(context.Background(), s, locs, vid, n1, req1, "", breaker); err != nil {
		t.Fatalf("healthy write failed: %v", err)
	}

	// Now inject partial write failure on peer 2 for brand new needle 2.
	peer2ShouldFail.Store(true)
	n2Data := []byte("abcdefghij")
	n2 := &needle.Needle{
		Id: types.NeedleId(2), Cookie: types.Cookie(0x22222222),
		Data: n2Data, DataSize: uint32(len(n2Data)), Checksum: needle.NewCRC(n2Data), Name: []byte("orphan"),
	}
	req2, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:18080/%d,2", vid), nil)
	if _, err := replicatedWriteWithLocations(context.Background(), s, locs, vid, n2, req2, "", breaker); err == nil {
		t.Fatal("expected partial write to fail closed")
	}

	// Local orphan needle 2 must be tombstoned (unreadable, not counted as live).
	if vol.HasNeedle(types.NeedleId(2)) {
		t.Fatal("local orphan needle 2 still live after failed replication")
	}
	readBack := &needle.Needle{Id: types.NeedleId(2), Cookie: types.Cookie(0x22222222)}
	if _, err := s.ReadVolumeNeedle(vid, readBack, nil, nil); !errors.Is(err, storage.ErrorDeleted) {
		t.Fatalf("expected storage.ErrorDeleted reading cleaned-up orphan needle 2, got: %v", err)
	}
	if live := vol.FileCount() - vol.DeletedCount(); live != 1 {
		t.Fatalf("expected exactly 1 live needle (needle 1), got %d", live)
	}

	// Peer 1 accepted POST for needle 2 and must have received DELETE cleanup for it.
	mu.Lock()
	gotDeletes := append([]string(nil), peer1Deletes...)
	mu.Unlock()
	wantPath := fmt.Sprintf("/%d,2", vid)
	foundDelete := false
	for _, p := range gotDeletes {
		if p == wantPath {
			foundDelete = true
			break
		}
	}
	if !foundDelete {
		t.Fatalf("expected peer 1 to receive orphan DELETE %q, got deletes=%v", wantPath, gotDeletes)
	}

	// Previously committed needle 1 must still be intact and readable.
	readN1 := &needle.Needle{Id: types.NeedleId(1), Cookie: types.Cookie(0x11111111)}
	if _, err := s.ReadVolumeNeedle(vid, readN1, nil, nil); err != nil {
		t.Fatalf("expected committed needle 1 to remain readable, got: %v", err)
	}
	if string(readN1.Data) != "0123456789" {
		t.Fatalf("committed needle 1 data corrupted: got %q", string(readN1.Data))
	}
}

// TestStorageExhaustionReadOnlyRecoveryAndConvergence drives a real DiskLocation
// through disk exhaustion -> read-only rejection -> hysteresis hold -> capacity
// recovery -> full replication convergence across primary + peer.
func TestStorageExhaustionReadOnlyRecoveryAndConvergence(t *testing.T) {
	const vid = needle.VolumeId(2103)
	s := newTestStoreWithVolumeReplica(t, vid, "001", util.MinFreeSpace{Type: util.AsPercent, Percent: 5})
	vol := s.GetVolume(vid)
	loc := s.Locations[0]

	var (
		peerMu      sync.Mutex
		peerNeedles = make(map[string]int)
	)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerMu.Lock()
		if r.Method == http.MethodPost {
			peerNeedles[r.URL.Path]++
		}
		peerMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 9})
	}))
	defer peer.Close()

	peerURL, _ := url.Parse(peer.URL)
	locs := []operation.Location{{Url: peerURL.Host}}
	breaker := NewReplicaBreaker(ReplicaBreakerConfig{BaseCooldown: 1 * time.Second, JitterRatio: 0})

	writeID := func(id uint64) error {
		payload := []byte("converge!")
		n := &needle.Needle{
			Id:       types.NeedleId(id),
			Cookie:   types.Cookie(0xfeedface),
			Data:     payload,
			DataSize: uint32(len(payload)),
			Checksum: needle.NewCRC(payload),
			Name:     []byte(fmt.Sprintf("c-%d", id)),
		}
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:18080/%d,%x", vid, id), nil)
		_, err := replicatedWriteWithLocations(context.Background(), s, locs, vid, n, req, "", breaker)
		return err
	}

	// Phase 1: Healthy writes converge across local and peer.
	for id := uint64(1); id <= 5; id++ {
		if err := writeID(id); err != nil {
			t.Fatalf("phase 1 write %d failed: %v", id, err)
		}
	}

	now := time.Unix(1_700_000_000, 0)
	const totalBytes uint64 = 100 << 30 // 100 GiB test volume filesystem

	// Phase 2: Warning/Critical (95%-97% used) restricts NEW volume allocation
	// while keeping existing production volumes WRITABLE.
	aWarn := loc.UpdateDiskPressure(4<<30, totalBytes, 4.0, now)
	if !aWarn.RestrictNewAlloc || aWarn.ForceReadOnly || vol.IsReadOnly() {
		t.Fatalf("expected 96%% used to restrict new allocs only, keeping existing volume writable: %+v ro=%v", aWarn, vol.IsReadOnly())
	}
	if err := writeID(6); err != nil {
		t.Fatalf("expected existing volume write to succeed at 96%% utilization: %v", err)
	}

	// Phase 3: Emergency disk exhaustion (99.5% used < 1% reserve) -> volume becomes read-only.
	aEmerg := loc.UpdateDiskPressure(512<<20, totalBytes, 0.5, now.Add(time.Minute))
	if !aEmerg.ForceReadOnly || !loc.IsDiskSpaceEmergency() || !vol.IsReadOnly() {
		t.Fatalf("expected emergency exhaustion to mark volume read-only: %+v ro=%v", aEmerg, vol.IsReadOnly())
	}
	if err := writeID(10); err == nil || !strings.Contains(strings.ToLower(err.Error()), "is read only") {
		t.Fatalf("expected local read-only error under emergency exhaustion, got: %v", err)
	}
	// Peer must NOT have received needle 10 since local write failed first.
	peerMu.Lock()
	if peerNeedles[fmt.Sprintf("/%d,a", vid)] != 0 {
		peerMu.Unlock()
		t.Fatal("peer received needle even though local volume was read-only")
	}
	peerMu.Unlock()

	// Phase 4: Partial recovery to 98.5% used (1.5% free) stays inside 2% emergency
	// hysteresis band (must clear below 97%) -> remains read-only!
	aHyst := loc.UpdateDiskPressure(1536<<20, totalBytes, 1.5, now.Add(2*time.Minute))
	if !aHyst.ForceReadOnly || !vol.IsReadOnly() {
		t.Fatalf("expected hysteresis to keep volume read-only at 98.5%%: %+v ro=%v", aHyst, vol.IsReadOnly())
	}
	if err := writeID(11); err == nil || !strings.Contains(strings.ToLower(err.Error()), "is read only") {
		t.Fatalf("expected read-only error inside emergency hysteresis band, got: %v", err)
	}

	// Phase 5: Disk recovers to 96.5% used -> clears Emergency (existing volumes
	// writable again!) while remaining in Critical/Warning (new alloc restricted),
	// then recovers to 90% used -> fully open; replication converges!
	aPartial := loc.UpdateDiskPressure(3584<<20, totalBytes, 3.5, now.Add(3*time.Minute))
	if aPartial.ForceReadOnly || vol.IsReadOnly() || !loc.IsDiskSpaceLow() {
		t.Fatalf("expected recovery to 96.5%% to re-enable existing volume writes while keeping new allocs restricted: %+v ro=%v", aPartial, vol.IsReadOnly())
	}
	aFull := loc.UpdateDiskPressure(10<<30, totalBytes, 10.0, now.Add(4*time.Minute))
	if aFull.RestrictNewAlloc || aFull.ForceReadOnly || vol.IsReadOnly() {
		t.Fatalf("expected disk recovery to 90%% to clear all restrictions: %+v ro=%v", aFull, vol.IsReadOnly())
	}
	for id := uint64(20); id <= 25; id++ {
		if err := writeID(id); err != nil {
			t.Fatalf("post-recovery write %d failed: %v", id, err)
		}
	}

	// Verify full convergence: every committed needle (1..6 and 20..25) is readable
	// locally AND present on the remote peer, while rejected needles (10, 11) are absent everywhere.
	expectedCommitted := []uint64{1, 2, 3, 4, 5, 6, 20, 21, 22, 23, 24, 25}
	for _, id := range expectedCommitted {
		rn := &needle.Needle{Id: types.NeedleId(id), Cookie: types.Cookie(0xfeedface)}
		if _, err := s.ReadVolumeNeedle(vid, rn, nil, nil); err != nil {
			t.Fatalf("committed needle %d missing locally: %v", id, err)
		}
		if string(rn.Data) != "converge!" {
			t.Fatalf("committed needle %d data mismatch: %q", id, string(rn.Data))
		}
		peerMu.Lock()
		cnt := peerNeedles[fmt.Sprintf("/%d,%x", vid, id)]
		peerMu.Unlock()
		if cnt != 1 {
			t.Fatalf("committed needle %d expected 1 copy on peer, got %d", id, cnt)
		}
	}
	for _, rejectedID := range []uint64{10, 11} {
		if vol.HasNeedle(types.NeedleId(rejectedID)) {
			t.Fatalf("rejected needle %d unexpectedly present locally", rejectedID)
		}
	}
}

// TestConcurrentBreakerMultiPeerRaceStress exercises concurrent replicated writes
// across a 3-copy volume while one peer flips between read-only and healthy,
// verifying under -race: no races, no wedged half-open probes, no acks during
// outage, and zero live orphans for failed writes.
func TestConcurrentBreakerMultiPeerRaceStress(t *testing.T) {
	const vid = needle.VolumeId(2104)
	s := newTestStoreWithVolumeReplica(t, vid, "002", util.MinFreeSpace{Type: util.AsPercent, Percent: 1})
	vol := s.GetVolume(vid)

	var peer2Fail atomic.Bool
	peer1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 6})
	}))
	defer peer1.Close()

	peer2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if peer2Fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": fmt.Sprintf("failed to write to local disk: volume %d is read only", vid),
			})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": 6})
	}))
	defer peer2.Close()

	p1URL, _ := url.Parse(peer1.URL)
	p2URL, _ := url.Parse(peer2.URL)
	locs := []operation.Location{{Url: p1URL.Host}, {Url: p2URL.Host}}

	var clockMu sync.Mutex
	now := time.Unix(1700000000, 0)
	breaker := NewReplicaBreaker(ReplicaBreakerConfig{
		BaseCooldown: 100 * time.Millisecond,
		MaxCooldown:  400 * time.Millisecond,
		JitterRatio:  0,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	})

	// Phase 1: Outage under concurrent load — zero writes may succeed.
	peer2Fail.Store(true)
	var (
		nextID       atomic.Uint64
		outageAcks   atomic.Int64
		wg           sync.WaitGroup
	)
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				id := nextID.Add(1)
				n := &needle.Needle{
					Id: types.NeedleId(id), Cookie: types.Cookie(0xabcdef01),
					Data: []byte("stress"), DataSize: 6, Name: []byte("s"),
				}
				req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:18080/%d,%x", vid, id), nil)
				if _, err := replicatedWriteWithLocations(context.Background(), s, locs, vid, n, req, "", breaker); err == nil {
					outageAcks.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	if acks := outageAcks.Load(); acks != 0 {
		t.Fatalf("durability violation: %d writes acknowledged while peer 2 was read-only", acks)
	}
	if live := vol.FileCount() - vol.DeletedCount(); live != 0 {
		t.Fatalf("expected 0 live orphan needles after outage burst, got %d", live)
	}

	// Phase 2: Peer 2 recovers and cooldown elapses -> all concurrent writes succeed.
	peer2Fail.Store(false)
	clockMu.Lock()
	now = now.Add(time.Second)
	clockMu.Unlock()

	var recoveryErrs atomic.Int64
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				id := nextID.Add(1)
				n := &needle.Needle{
					Id: types.NeedleId(id), Cookie: types.Cookie(0xabcdef01),
					Data: []byte("stress"), DataSize: 6, Name: []byte("s"),
				}
				req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:18080/%d,%x", vid, id), nil)
				if _, err := replicatedWriteWithLocations(context.Background(), s, locs, vid, n, req, "", breaker); err != nil {
					// Concurrent callers arriving while the single half-open probe is
					// still in flight legitimately see ErrReplicaBreakerOpen; retry once.
					if errors.As(err, new(*ErrReplicaBreakerOpen)) {
						time.Sleep(15 * time.Millisecond)
						if _, err2 := replicatedWriteWithLocations(context.Background(), s, locs, vid, n, req, "", breaker); err2 == nil {
							continue
						}
					}
					recoveryErrs.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	if errs := recoveryErrs.Load(); errs != 0 {
		t.Fatalf("expected 0 post-recovery write errors, got %d", errs)
	}
}

func TestReplicaBreakerIsolationAndBoundedBackoff(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := NewReplicaBreaker(ReplicaBreakerConfig{
		BaseCooldown: 2 * time.Second,
		MaxCooldown:  60 * time.Second,
		JitterRatio:  0,
		LogInterval:  10 * time.Second,
		Now:          func() time.Time { return now },
	})

	roErr := errors.New("failed to write to local disk: volume 1695 is read only")
	tripped, shouldLog, suppressed, cooldown := b.RecordFailure(1695, "10.0.0.235:8080", roErr)
	if !tripped || !shouldLog || suppressed != 0 || cooldown != 2*time.Second {
		t.Fatalf("unexpected initial read-only failure result: tripped=%v log=%v sup=%d cd=%s",
			tripped, shouldLog, suppressed, cooldown)
	}

	// Per-volume read-only error must block volume 1695 but NOT unrelated volume 2000 on the same peer.
	if err := b.Allow(1695, "10.0.0.235:8080"); err == nil || !strings.Contains(err.Error(), "replica breaker open") {
		t.Fatalf("expected volume 1695 to be blocked, got %v", err)
	}
	if err := b.Allow(2000, "10.0.0.235:8080"); err != nil {
		t.Fatalf("expected unrelated volume 2000 to remain allowed on read-only error, got %v", err)
	}

	// Subsequent failures within LogInterval suppress log spam and escalate cooldown up to 60s.
	var lastCD time.Duration
	for i := 0; i < 8; i++ {
		_, logNow, _, cd := b.RecordFailure(1695, "10.0.0.235:8080", roErr)
		if logNow {
			t.Fatalf("expected log suppression inside 10s interval on iter %d", i)
		}
		lastCD = cd
	}
	if lastCD != 60*time.Second {
		t.Fatalf("expected cooldown clamped at MaxCooldown=60s, got %s", lastCD)
	}

	// After LogInterval elapses, the next failure logs and reports all suppressed events.
	now = now.Add(11 * time.Second)
	_, logNow, sup, _ := b.RecordFailure(1695, "10.0.0.235:8080", roErr)
	if !logNow || sup != 8 {
		t.Fatalf("expected rate-limited summary log with suppressed=8, got log=%v sup=%d", logNow, sup)
	}

	// Peer-wide connection failure blocks ALL volumes on that peer.
	_, _, _, _ = b.RecordFailure(42, "10.0.0.57:8080", errors.New("connection refused"))
	for _, vid := range []needle.VolumeId{1, 42, 9999} {
		var bo *ErrReplicaBreakerOpen
		if err := b.Allow(vid, "10.0.0.57:8080"); !errors.As(err, &bo) || !bo.PeerWide {
			t.Fatalf("expected peer-wide breaker open for volume %d, got %v", vid, err)
		}
	}

	b.RecordSuccess(42, "10.0.0.57:8080")
	if err := b.Allow(9999, "10.0.0.57:8080"); err != nil {
		t.Fatalf("expected peer-wide breaker cleared after RecordSuccess, got %v", err)
	}

	// AllowAll atomic check: when peerA is past cooldown (eligible for half-open)
	// and peerB is still open, peerA MUST NOT be promoted to half-open.
	_, _, _, _ = b.RecordFailure(77, "peerA:8080", roErr)
	now = now.Add(1 * time.Second)
	_, _, _, _ = b.RecordFailure(77, "peerB:8080", roErr)
	now = now.Add(1500 * time.Millisecond) // peerA cooldown expired (2.5s >= 2s), peerB still open (1.5s < 2s)
	if err := b.AllowAll(77, []string{"peerA:8080", "peerB:8080"}); err == nil {
		t.Fatal("expected AllowAll to fail closed while peerB is still open")
	}
	// peerA must NOT be wedged in half-open; calling Allow(peerA) directly must still admit a probe.
	if err := b.Allow(77, "peerA:8080"); err != nil {
		t.Fatalf("expected peerA to remain probeable after failed AllowAll, got: %v", err)
	}
	// ReleaseProbe reverts half-open back to immediately probeable without penalty.
	b.ReleaseProbe(77, "peerA:8080")
	if err := b.Allow(77, "peerA:8080"); err != nil {
		t.Fatalf("expected peerA to be immediately probeable after ReleaseProbe, got: %v", err)
	}
}

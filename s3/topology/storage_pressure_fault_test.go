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
	t.Helper()
	dir := t.TempDir()
	s := storage.NewStore(
		pb.DialOption{},
		"127.0.0.1", 18080, 28080,
		"http://127.0.0.1:18080", "test-store",
		[]string{dir},
		[]int32{16},
		[]util.MinFreeSpace{{Type: util.AsPercent, Percent: 1}},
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
	if err := s.AddVolume(vid, "", storage.NeedleMapInMemory, "001", "", 0, needle.Version3, 0, types.HardDriveType, 0); err != nil {
		t.Fatalf("AddVolume(%d): %v", vid, err)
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
	// Only the very first write (before breaker opened) touched local volume.
	// Every subsequent write failed fast before WriteVolumeNeedle -> no orphan bloat.
	if delta := vol.FileCount() - localBeforeOutage; delta > 1 {
		t.Fatalf("expected <=1 local needle written while peer was broken, got %d orphans", delta)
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
}

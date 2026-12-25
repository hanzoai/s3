package topology

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPeerBreakerProbesWithinFiveSecondsAndClosesOnSuccess(t *testing.T) {
	now := time.Unix(1000, 0)
	b := NewReplicaBreaker(ReplicaBreakerConfig{Now: func() time.Time { return now }})
	const peer = "192.0.2.1:8080"
	down := errors.New("dial tcp: i/o timeout")

	// however long the peer stays away
	for i := range 20 {
		_, _, _, cooldown := b.RecordFailure(1, peer, down)
		if cooldown > 5*time.Second {
			t.Fatalf("failure %d: cooldown %v, want at most 5s", i+1, cooldown)
		}
		now = now.Add(5 * time.Second)
		if err := b.Allow(2, peer); err != nil {
			t.Fatalf("failure %d: no probe after 5s: %v", i+1, err)
		}
		if err := b.Allow(3, peer); err == nil {
			t.Fatal("a second writer must not join the probe at once")
		}
	}
	// a probe that hangs does not hold the next one back for longer
	now = now.Add(5 * time.Second)
	if err := b.Allow(2, peer); err != nil {
		t.Fatalf("no new probe 5s after a hanging one: %v", err)
	}

	b.RecordSuccess(2, peer)
	for range 3 {
		if err := b.Allow(3, peer); err != nil {
			t.Fatalf("breaker still open after a success: %v", err)
		}
	}
}

func TestReadOnlyVolumeBreakerKeepsItsLongPauseAndSaysWhy(t *testing.T) {
	now := time.Unix(1000, 0)
	b := NewReplicaBreaker(ReplicaBreakerConfig{Now: func() time.Time { return now }, JitterRatio: 0})
	const peer = "192.0.2.1:8080"
	for range 10 {
		b.RecordFailure(7, peer, errors.New("volume 7 is read only"))
	}
	now = now.Add(30 * time.Second)
	err := b.Allow(7, peer)
	if err == nil {
		t.Fatal("a read-only volume must stay open past 30s")
	}
	if !strings.Contains(err.Error(), "replica breaker open") || !strings.Contains(err.Error(), "is read only") {
		t.Fatalf("error does not name the cause: %v", err)
	}
}

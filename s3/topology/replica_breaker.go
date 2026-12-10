package topology

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/storage/needle"
)

type breakerState int

const (
	breakerHealthy breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// ReplicaBreakerConfig bounds failure cooldowns and warning log rates for
// replication peers/volumes experiencing storage pressure or unavailability.
type ReplicaBreakerConfig struct {
	BaseCooldown time.Duration
	MaxCooldown  time.Duration
	JitterRatio  float64
	LogInterval  time.Duration
	Now          func() time.Time
}

func defaultReplicaBreakerConfig() ReplicaBreakerConfig {
	return ReplicaBreakerConfig{
		BaseCooldown: 2 * time.Second,
		MaxCooldown:  60 * time.Second,
		JitterRatio:  0.25,
		LogInterval:  10 * time.Second,
		Now:          time.Now,
	}
}

type breakerKey struct {
	vid  needle.VolumeId
	peer string
}

type breakerEntry struct {
	state      breakerState
	failures   int
	openUntil  time.Time
	lastLog    time.Time
	suppressed int64
}

// ReplicaBreaker coordinates shared per-(volume, peer) and per-peer
// availability state so unavailable or read-only replicas fail fast before
// writing local needles or opening redundant network connections.
type ReplicaBreaker struct {
	mu      sync.Mutex
	cfg     ReplicaBreakerConfig
	entries map[breakerKey]*breakerEntry
}

func NewReplicaBreaker(cfg ReplicaBreakerConfig) *ReplicaBreaker {
	def := defaultReplicaBreakerConfig()
	if cfg.BaseCooldown <= 0 {
		cfg.BaseCooldown = def.BaseCooldown
	}
	if cfg.MaxCooldown < cfg.BaseCooldown {
		cfg.MaxCooldown = max(def.MaxCooldown, cfg.BaseCooldown)
	}
	if cfg.JitterRatio < 0 || cfg.JitterRatio > 0.9 {
		cfg.JitterRatio = def.JitterRatio
	}
	if cfg.LogInterval <= 0 {
		cfg.LogInterval = def.LogInterval
	}
	if cfg.Now == nil {
		cfg.Now = def.Now
	}
	return &ReplicaBreaker{
		cfg:     cfg,
		entries: make(map[breakerKey]*breakerEntry),
	}
}

var defaultReplicaBreaker = NewReplicaBreaker(defaultReplicaBreakerConfig())

// ErrReplicaBreakerOpen indicates replication to a degraded or read-only peer
// was short-circuited by the shared circuit breaker.
type ErrReplicaBreakerOpen struct {
	VolumeID needle.VolumeId
	Peer     string
	Wait     time.Duration
	PeerWide bool
}

func (e *ErrReplicaBreakerOpen) Error() string {
	return fmt.Sprintf("replica breaker open: volume %d replica %s temporarily unavailable (retry in %s)",
		e.VolumeID, e.Peer, e.Wait.Round(time.Millisecond))
}

// IsReplicaStoragePressureError reports whether err indicates the remote replica
// cannot accept writes due to read-only volume state or disk exhaustion.
func IsReplicaStoragePressureError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "is read only") ||
		strings.Contains(msg, "no space left") ||
		strings.Contains(msg, "disk space") ||
		strings.Contains(msg, "read-only file system")
}

// IsReplicaPeerDownError reports whether err indicates the remote peer process
// is unreachable or overloaded.
func IsReplicaPeerDownError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "status code 503") ||
		strings.Contains(msg, "status code 502") ||
		strings.Contains(msg, "status code 500")
}

func isPeerWideFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no space left") {
		return true
	}
	return IsReplicaPeerDownError(err) && !strings.Contains(msg, "is read only")
}

// Allow checks both peer-wide and per-(volume, peer) circuit state.
// If a breaker is open and its cooldown has elapsed, exactly one caller is
// admitted as a half-open probe while concurrent callers fail fast.
func (b *ReplicaBreaker) Allow(vid needle.VolumeId, peer string) error {
	if b == nil || peer == "" {
		return nil
	}
	now := b.cfg.Now()

	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.checkEntryLocked(breakerKey{vid: 0, peer: peer}, vid, peer, true, now); err != nil {
		return err
	}
	if vid != 0 {
		if err := b.checkEntryLocked(breakerKey{vid: vid, peer: peer}, vid, peer, false, now); err != nil {
			return err
		}
	}
	return nil
}

func (b *ReplicaBreaker) checkEntryLocked(k breakerKey, vid needle.VolumeId, peer string, peerWide bool, now time.Time) error {
	e := b.entries[k]
	if e == nil || e.state == breakerHealthy {
		return nil
	}
	switch e.state {
	case breakerOpen:
		if now.Before(e.openUntil) {
			return &ErrReplicaBreakerOpen{
				VolumeID: vid,
				Peer:     peer,
				Wait:     e.openUntil.Sub(now),
				PeerWide: peerWide,
			}
		}
		e.state = breakerHalfOpen
		return nil
	case breakerHalfOpen:
		wait := e.openUntil.Sub(now)
		if wait <= 0 {
			wait = 250 * time.Millisecond
		}
		return &ErrReplicaBreakerOpen{
			VolumeID: vid,
			Peer:     peer,
			Wait:     wait,
			PeerWide: peerWide,
		}
	default:
		return nil
	}
}

// RecordSuccess closes any open/half-open breaker for (vid, peer) and its peer entry.
func (b *ReplicaBreaker) RecordSuccess(vid needle.VolumeId, peer string) {
	if b == nil || peer == "" {
		return
	}
	b.mu.Lock()
	delete(b.entries, breakerKey{vid: 0, peer: peer})
	if vid != 0 {
		delete(b.entries, breakerKey{vid: vid, peer: peer})
	}
	b.mu.Unlock()
}

// RecordFailure updates breaker state on replication failure and returns whether
// the failure should be logged under the rate limit plus the number of prior
// suppressed log lines.
func (b *ReplicaBreaker) RecordFailure(vid needle.VolumeId, peer string, err error) (tripped bool, shouldLog bool, suppressed int64, cooldown time.Duration) {
	if b == nil || peer == "" || err == nil {
		return false, true, 0, 0
	}
	if !IsReplicaStoragePressureError(err) && !IsReplicaPeerDownError(err) {
		return false, true, 0, 0
	}
	now := b.cfg.Now()
	peerWide := isPeerWideFailure(err)

	b.mu.Lock()
	defer b.mu.Unlock()

	k := breakerKey{vid: vid, peer: peer}
	if peerWide {
		k = breakerKey{vid: 0, peer: peer}
	}
	e := b.entries[k]
	if e == nil {
		e = &breakerEntry{}
		b.entries[k] = e
	}
	wasOpen := e.state == breakerOpen
	e.failures++
	cooldown = b.nextCooldown(e.failures)
	e.state = breakerOpen
	e.openUntil = now.Add(cooldown)

	if !wasOpen || e.lastLog.IsZero() || now.Sub(e.lastLog) >= b.cfg.LogInterval {
		suppressed = e.suppressed
		e.suppressed = 0
		e.lastLog = now
		shouldLog = true
	} else {
		e.suppressed++
	}
	return true, shouldLog, suppressed, cooldown
}

func (b *ReplicaBreaker) nextCooldown(failures int) time.Duration {
	shift := max(0, min(failures-1, 10))
	d := b.cfg.BaseCooldown << shift
	if d > b.cfg.MaxCooldown || d <= 0 {
		d = b.cfg.MaxCooldown
	}
	if b.cfg.JitterRatio > 0 {
		delta := float64(d) * b.cfg.JitterRatio
		d = time.Duration(float64(d) + (rand.Float64()*2-1)*delta)
		if d < 100*time.Millisecond {
			d = 100 * time.Millisecond
		}
		if d > b.cfg.MaxCooldown {
			d = b.cfg.MaxCooldown
		}
	}
	return d
}

// LogFailure emits a rate-limited warning for replication failures handled by b.
func (b *ReplicaBreaker) LogFailure(vid needle.VolumeId, peer string, err error) {
	tripped, shouldLog, suppressed, cooldown := b.RecordFailure(vid, peer, err)
	if !shouldLog {
		return
	}
	if tripped {
		glog.Warningf("replication breaker opened volume=%d peer=%s cooldown=%s suppressed=%d err=%v",
			vid, peer, cooldown.Round(time.Millisecond), suppressed, err)
		return
	}
	glog.Errorf("replication-UploadData volume=%d peer=%s err=%v", vid, peer, err)
}

package s3server

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hanzoai/ha"
	"github.com/hanzoai/ha/adapters"
	"github.com/hanzoai/ha/kine"
	"github.com/hanzoai/ha/lease"
	"github.com/hanzoai/ha/quasarha"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/topology"
)

const (
	// DefaultQuasarMasterLeaseKey is the kine/etcd key used for S3 master
	// single-writer lease election over shared hanzod Quasar (:2379).
	DefaultQuasarMasterLeaseKey = "/hanzo/ha/s3/master"
	defaultQuasarLeaseTTL       = 15 * time.Second
	defaultQuasarRenewInterval  = 4 * time.Second
)

var (
	// ErrQuasarQuorumLost indicates the shared hanzod Quasar (:2379) lease store
	// is unreachable or lost quorum; the master fails closed and refuses writes.
	ErrQuasarQuorumLost = errors.New("quasar coordinator: quorum lost (fail-closed)")
	// ErrQuasarStaleEpoch indicates a write or allocation attempted to use a
	// superseded writer lease epoch.
	ErrQuasarStaleEpoch = errors.New("quasar coordinator: stale writer epoch (fenced)")
)

// QuasarCoordinatorConfig configures a zero-Raft Quasar-backed topology.Coordinator
// over hanzoai/ha (kine.Store -> lease.Elector -> adapters.S3Coordinator).
type QuasarCoordinatorConfig struct {
	Topo           *topology.Topology
	Self           pb.ServerAddress
	Peers          []pb.ServerAddress
	Endpoints      []string
	Store          lease.Store
	KineDial       func(endpoints []string, dialTimeout time.Duration) (kine.KVClient, error)
	LeaseKey       string
	LeaseTTL       time.Duration
	RenewInterval  time.Duration
	TakeoverJitter time.Duration
	Authority      *quasarha.Authority
	ProbeHealth    func(ctx context.Context, m ha.Member) bool
	Now            func() time.Time
}

// QuasarCoordinator replaces HashiCorp Raft and advisory lowest-address pinning
// with linearizable, monotonically epoch-fenced master election backed by
// hanzoai/ha over shared hanzod Quasar (:2379).
type QuasarCoordinator struct {
	topo          *topology.Topology
	elector       *lease.Elector
	s3Coord       *adapters.S3Coordinator
	authority     *quasarha.Authority
	ownedKine     *kine.Store
	renewInterval time.Duration
	now           func() time.Time

	allocMu sync.Mutex

	mu          sync.RWMutex
	self        pb.ServerAddress
	members     []pb.ServerAddress
	writer      pb.ServerAddress
	isWriter    bool
	activeLease *lease.WriterLease
	epoch       uint64
	lastErr     error
	started     bool
	stopped     bool
	cancel      context.CancelFunc
	wg          sync.WaitGroup
}

var _ topology.Coordinator = (*QuasarCoordinator)(nil)

// NewQuasarCoordinator constructs a zero-Raft Quasar master coordinator.
func NewQuasarCoordinator(cfg QuasarCoordinatorConfig) (*QuasarCoordinator, error) {
	if cfg.Topo == nil {
		return nil, fmt.Errorf("quasar coordinator: topology is required")
	}
	if cfg.Self == "" {
		return nil, fmt.Errorf("quasar coordinator: self address is required")
	}
	leaseKey := strings.TrimSpace(cfg.LeaseKey)
	if leaseKey == "" {
		leaseKey = DefaultQuasarMasterLeaseKey
	}
	ttl := cfg.LeaseTTL
	if ttl <= 0 {
		ttl = defaultQuasarLeaseTTL
	}
	renew := cfg.RenewInterval
	if renew <= 0 {
		renew = defaultQuasarRenewInterval
		if ttl < 12*time.Second {
			renew = ttl / 3
		}
		if renew <= 0 {
			renew = 100 * time.Millisecond
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var (
		store     lease.Store
		ownedKine *kine.Store
	)
	if cfg.Store != nil {
		store = cfg.Store
	} else if len(cfg.Endpoints) > 0 {
		ownedKine = kine.NewStore(kine.Config{
			Endpoints: cfg.Endpoints,
			Dial:      cfg.KineDial,
		})
		store = ownedKine
	} else {
		return nil, fmt.Errorf("quasar coordinator: either Store or Endpoints (:2379) is required")
	}

	selfMember := ha.Member{ID: string(cfg.Self), Addr: string(cfg.Self)}
	haPeers, sortedMembers := buildHaPeers(cfg.Self, cfg.Peers)

	elector, err := lease.NewElector(lease.ElectorConfig{
		Store:          store,
		Key:            leaseKey,
		Self:           selfMember,
		Peers:          haPeers,
		LeaseTTL:       ttl,
		RenewInterval:  renew,
		TakeoverJitter: cfg.TakeoverJitter,
		Authority:      cfg.Authority,
		ProbeHealth:    cfg.ProbeHealth,
		Now:            nowFn,
	})
	if err != nil {
		if ownedKine != nil {
			ownedKine.Close()
		}
		return nil, fmt.Errorf("quasar coordinator elector: %w", err)
	}

	s3Coord, err := adapters.NewS3Coordinator(elector, cfg.Authority)
	if err != nil {
		if ownedKine != nil {
			ownedKine.Close()
		}
		return nil, fmt.Errorf("quasar coordinator adapter: %w", err)
	}

	return &QuasarCoordinator{
		topo:          cfg.Topo,
		elector:       elector,
		s3Coord:       s3Coord,
		authority:     cfg.Authority,
		ownedKine:     ownedKine,
		renewInterval: renew,
		now:           nowFn,
		self:          cfg.Self,
		members:       sortedMembers,
	}, nil
}

// CoordinatorMode identifies the active coordination backend for /cluster/status.
func (c *QuasarCoordinator) CoordinatorMode() string {
	return "quasar"
}

// FencingEpoch returns the highest monotonically verified lease epoch observed.
func (c *QuasarCoordinator) FencingEpoch() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.epoch
}

// ActiveLease returns a copy of the currently held writer lease, if any.
func (c *QuasarCoordinator) ActiveLease() (lease.WriterLease, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.isWriter || c.activeLease == nil {
		return lease.WriterLease{}, false
	}
	if !c.now().UTC().Before(c.activeLease.ExpiresAt) {
		return lease.WriterLease{}, false
	}
	cp := *c.activeLease
	return cp, true
}

// Start launches the background Quasar lease reconciliation/renewal loop after
// running an immediate initial Reconcile so startup reflects live quorum state.
func (c *QuasarCoordinator) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	_, _ = c.Reconcile(ctx)

	c.mu.Lock()
	if c.started || c.stopped {
		c.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.started = true
	c.wg.Add(1)
	c.mu.Unlock()

	go c.reconcileLoop(loopCtx)
}

// Stop terminates the background reconciliation loop and closes any owned kine client.
func (c *QuasarCoordinator) Stop() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.stopped = true
	cancel := c.cancel
	c.cancel = nil
	c.isWriter = false
	c.activeLease = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
	if c.ownedKine != nil {
		c.ownedKine.Close()
	}
}

func (c *QuasarCoordinator) reconcileLoop(ctx context.Context) {
	defer c.wg.Done()
	ticker := time.NewTicker(c.renewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := c.Reconcile(ctx); err != nil {
				glog.V(1).Infof("quasar coordinator reconcile: %v", err)
			}
		}
	}
}

// Reconcile performs one atomic Quasar lease reconciliation step against the
// shared store, updating local writer authority and monotonic epoch fencing.
// On quorum loss or invalid/stale lease it fails closed.
func (c *QuasarCoordinator) Reconcile(ctx context.Context) (lease.Decision, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dec, err := c.elector.Reconcile(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.stopped {
		c.isWriter = false
		c.activeLease = nil
		return lease.Decision{WriteAuthorized: false, Source: "stopped"}, ErrQuasarQuorumLost
	}

	if err != nil {
		// Fail closed on store/quorum/cert/epoch errors: revoke local writer authority.
		c.isWriter = false
		c.activeLease = nil
		c.lastErr = err
		if dec.QuorumDegraded {
			c.writer = ""
			return dec, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, err)
		}
		if dec.Lease.Epoch > c.epoch {
			c.epoch = dec.Lease.Epoch
		}
		if dec.Lease.Addr != "" && c.now().UTC().Before(dec.Lease.ExpiresAt) {
			c.writer = pb.ServerAddress(dec.Lease.Addr)
		} else {
			c.writer = ""
		}
		return dec, err
	}

	c.lastErr = nil
	if dec.Lease.Epoch > c.epoch {
		c.epoch = dec.Lease.Epoch
	}

	if !dec.WriteAuthorized {
		c.isWriter = false
		c.activeLease = nil
		if dec.Lease.Node != "" && c.now().UTC().Before(dec.Lease.ExpiresAt) {
			if dec.Lease.Addr != "" {
				c.writer = pb.ServerAddress(dec.Lease.Addr)
			} else {
				c.writer = pb.ServerAddress(dec.Lease.Node)
			}
		} else {
			c.writer = ""
		}
		if dec.Lease.Epoch > 0 && dec.Lease.Node != "" {
			_ = c.s3Coord.VerifyMetadataWrite(dec.Lease)
		}
		return dec, nil
	}

	// Verify Quasar PQ cert (when configured) and advance monotonic EpochFence.
	if fenceErr := c.s3Coord.VerifyMetadataWrite(dec.Lease); fenceErr != nil {
		c.isWriter = false
		c.activeLease = nil
		c.writer = ""
		c.lastErr = fenceErr
		return lease.Decision{
			Lease:           dec.Lease,
			WriteAuthorized: false,
			Source:          "fenced-by-epoch-fence",
		}, fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, fenceErr)
	}

	wasWriter := c.isWriter
	leaseCopy := dec.Lease
	c.isWriter = true
	c.activeLease = &leaseCopy
	c.writer = c.self
	if !wasWriter {
		c.topo.SetLastLeaderChangeTime(c.now())
	}
	return dec, nil
}

// ObserveLease verifies and admits an out-of-band WriterLease into the local
// monotonic fence, immediately fencing this node if a higher epoch exists.
func (c *QuasarCoordinator) ObserveLease(wl lease.WriterLease) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.s3Coord.VerifyMetadataWrite(wl); err != nil {
		return fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, err)
	}
	if wl.Epoch > c.epoch {
		c.epoch = wl.Epoch
	}
	if wl.Node != string(c.self) {
		c.isWriter = false
		c.activeLease = nil
		if wl.Addr != "" {
			c.writer = pb.ServerAddress(wl.Addr)
		} else {
			c.writer = pb.ServerAddress(wl.Node)
		}
	}
	return nil
}

// VerifyWrite fences a metadata/allocation operation against both the local lease
// TTL and the monotonic S3Coordinator EpochFence (and optional Quasar cert).
func (c *QuasarCoordinator) VerifyWrite() (lease.WriterLease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.verifyWriteLocked()
}

func (c *QuasarCoordinator) verifyWriteLocked() (lease.WriterLease, error) {
	if c.stopped || !c.isWriter || c.activeLease == nil {
		return lease.WriterLease{}, topology.ErrNotWriter
	}
	now := c.now().UTC()
	if !now.Before(c.activeLease.ExpiresAt) {
		c.isWriter = false
		c.activeLease = nil
		if c.writer == c.self {
			c.writer = ""
		}
		return lease.WriterLease{}, topology.ErrNotWriter
	}
	if err := c.s3Coord.VerifyMetadataWrite(*c.activeLease); err != nil {
		c.isWriter = false
		c.activeLease = nil
		if c.writer == c.self {
			c.writer = ""
		}
		return lease.WriterLease{}, fmt.Errorf("%w: %v", topology.ErrNotWriter, err)
	}
	return *c.activeLease, nil
}

// IsWriter reports whether this master currently holds a valid, unexpired,
// non-fenced Quasar writer lease.
func (c *QuasarCoordinator) IsWriter() bool {
	c.mu.RLock()
	if c.stopped || !c.isWriter || c.activeLease == nil {
		c.mu.RUnlock()
		return false
	}
	expired := !c.now().UTC().Before(c.activeLease.ExpiresAt)
	c.mu.RUnlock()
	if !expired {
		return true
	}
	// Self-fence immediately on expired TTL even before the next Reconcile tick.
	c.mu.Lock()
	if c.activeLease != nil && !c.now().UTC().Before(c.activeLease.ExpiresAt) {
		c.isWriter = false
		c.activeLease = nil
		if c.writer == c.self {
			c.writer = ""
		}
	}
	c.mu.Unlock()
	return false
}

// Writer returns the currently leased Quasar writer address, or "" if unknown/lost.
func (c *QuasarCoordinator) Writer() pb.ServerAddress {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.isWriter && c.activeLease != nil && !c.now().UTC().Before(c.activeLease.ExpiresAt) {
		return ""
	}
	return c.writer
}

// Members returns the known master members.
func (c *QuasarCoordinator) Members() []pb.ServerAddress {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]pb.ServerAddress, len(c.members))
	copy(out, c.members)
	return out
}

// SetMembers updates the advisory master membership list without altering the
// authoritative Quasar-leased writer (which comes strictly from lease.Elector).
func (c *QuasarCoordinator) SetMembers(self pb.ServerAddress, members []pb.ServerAddress) {
	if self == "" {
		c.mu.RLock()
		self = c.self
		c.mu.RUnlock()
	}
	_, sorted := buildHaPeers(self, members)
	c.mu.Lock()
	c.self = self
	c.members = sorted
	c.mu.Unlock()
}

// AllocateVolumeId reserves `count` globally unique, monotonically increasing
// volume IDs iff this master holds an active, unfenced Quasar writer lease.
func (c *QuasarCoordinator) AllocateVolumeId(count uint64) (start, end needle.VolumeId, err error) {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()

	if _, err := c.VerifyWrite(); err != nil {
		return 0, 0, err
	}
	if count == 0 {
		count = 1
	}
	cur := c.topo.GetMaxVolumeId()
	start = cur + 1
	end = cur + needle.VolumeId(count)
	c.topo.UpAdjustMaxVolumeId(end)
	return start, end, nil
}

// NextFileId reserves `count` file IDs iff this master holds an active,
// unfenced Quasar writer lease.
func (c *QuasarCoordinator) NextFileId(count uint64) (uint64, error) {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()

	if _, err := c.VerifyWrite(); err != nil {
		return 0, err
	}
	return c.topo.Sequence.NextFileId(count), nil
}

// ObserveMaxVolumeId raises the local volume ID allocation floor from heartbeats/recovery.
func (c *QuasarCoordinator) ObserveMaxVolumeId(vid needle.VolumeId) {
	c.topo.UpAdjustMaxVolumeId(vid)
}

// ObserveMaxFileId raises the local file ID floor from heartbeats/recovery.
func (c *QuasarCoordinator) ObserveMaxFileId(v uint64) {
	c.topo.Sequence.SetMax(v)
}

// EnsureTopologyId mints the cluster topology UUID iff this master holds the
// active Quasar writer lease and no topology ID has been recorded yet.
func (c *QuasarCoordinator) EnsureTopologyId() (string, error) {
	if id := c.topo.GetTopologyId(); id != "" {
		return id, nil
	}
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	if id := c.topo.GetTopologyId(); id != "" {
		return id, nil
	}
	if _, err := c.VerifyWrite(); err != nil {
		return "", nil
	}
	id := uuid.New().String()
	c.topo.SetTopologyId(id)
	return c.topo.GetTopologyId(), nil
}

func buildHaPeers(self pb.ServerAddress, members []pb.ServerAddress) ([]ha.Member, []pb.ServerAddress) {
	seen := make(map[pb.ServerAddress]struct{}, len(members)+1)
	sorted := make([]pb.ServerAddress, 0, len(members)+1)
	for _, m := range members {
		if m == "" {
			continue
		}
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		sorted = append(sorted, m)
	}
	if self != "" {
		if _, ok := seen[self]; !ok {
			sorted = append(sorted, self)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	haMembers := make([]ha.Member, 0, len(sorted))
	for _, m := range sorted {
		haMembers = append(haMembers, ha.Member{ID: string(m), Addr: string(m)})
	}
	return haMembers, sorted
}

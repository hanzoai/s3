package s3server

import (
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"hanzo.ai/ha"
	"hanzo.ai/ha/adapters"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/quasarha"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/topology"
)

const (
	// DefaultQuasarMasterLeaseKey is the canonical key used for S3 master
	// single-writer lease election over shared hanzod Quasar Pure-PQ ZAP (:9182),
	// matching adapters.DataPlaneByName("s3").LeaseKey.
	DefaultQuasarMasterLeaseKey = "/hanzo/ha/s3/master"
	defaultQuasarLeaseTTL       = 15 * time.Second
	defaultQuasarRenewInterval  = 4 * time.Second
	quasarStateSuffix           = "/state"
	quasarDialTimeout           = 2 * time.Second
	quasarRPCTimeout            = 2500 * time.Millisecond
	// fileIDRun is how many file ids one commit reserves. They are handed out from
	// memory, so an upload does not wait for the lease store. What a writer has not
	// used when it stops is skipped, never given out again.
	fileIDRun = 1 << 16
)

// CanonicalS3DataPlane returns the canonical hanzo.ai/ha DataPlaneSpec for S3
// ("/hanzo/ha/s3/master", quasarha.DomainDataS3).
func CanonicalS3DataPlane() adapters.DataPlaneSpec {
	spec, ok := adapters.DataPlaneByName("s3")
	if !ok {
		return adapters.DataPlaneSpec{
			Name:     "s3",
			Domain:   quasarha.DomainDataS3,
			LeaseKey: DefaultQuasarMasterLeaseKey,
			ZAPPort:  18901,
		}
	}
	return spec
}

// KinePurePQFromEnv reports whether 100% pure post-quantum mTLS 1.3
// (MLKEM1024 + FIPS 204 ML-DSA-65) is enabled for Quasar kine connections.
// Always true; Pure-PQ mTLS 1.3 is unconditional.
func KinePurePQFromEnv() bool {
	return true
}

func isPurePQTLSConfig(cfg *tls.Config) bool {
	return cfg != nil && len(cfg.CurvePreferences) == 1 && cfg.CurvePreferences[0] == tls.MLKEM1024
}

func validateMLDSACertEntry(parsed *x509.Certificate, isCA bool) error {
	if parsed == nil || parsed.PublicKeyAlgorithm != x509.MLDSA || parsed.IsCA != isCA {
		return fmt.Errorf("%w: certificate must be FIPS 204 ML-DSA-65 leaf / ML-DSA-65/87 CA", kine.ErrNonPQCertificate)
	}
	pub, ok := parsed.PublicKey.(*mldsa.PublicKey)
	if !ok || pub == nil || (pub.Parameters() != mldsa.MLDSA65() && !(isCA && pub.Parameters() == mldsa.MLDSA87())) {
		return fmt.Errorf("%w: certificate uses unsupported ML-DSA parameters (want ML-DSA-65 leaf / ML-DSA-65/87 CA)", kine.ErrNonPQCertificate)
	}
	if parsed.SignatureAlgorithm != x509.MLDSA65 && parsed.SignatureAlgorithm != x509.MLDSA87 {
		return fmt.Errorf("%w: certificate uses signature algorithm %v, want ML-DSA-65/87", kine.ErrNonPQCertificate, parsed.SignatureAlgorithm)
	}
	return nil
}

func validateMLDSATLSCert(cert tls.Certificate) error {
	if len(cert.Certificate) == 0 {
		return fmt.Errorf("%w: missing certificate chain", kine.ErrNonPQCertificate)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: parse certificate[%d]: %v", kine.ErrNonPQCertificate, i, err)
		}
		if err := validateMLDSACertEntry(parsed, i > 0); err != nil {
			return err
		}
	}
	return nil
}

// LoadKinePQTLSConfigFromEnv unconditionally builds a strict Pure-PQ mTLS 1.3
// *tls.Config (MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA) for Quasar HA
// connections. When HANZO_HA_TLS_{CERT,KEY,CA} are all unset, it falls back to
// HANZO_PQ_TLS_DIR (when set) or the canonical fleet bundle at
// /etc/hanzo/pq-zap-tls/{ca.crt,tls.crt,tls.key} when present on disk
// (defaulting ServerName to hanzo-pq-zap.internal unless overridden via
// HANZO_ZAP_TLS_SERVER_NAME). Fails closed if TLS materials are missing or
// non-ML-DSA-65.
func LoadKinePQTLSConfigFromEnv() (*tls.Config, bool, error) {
	return loadKinePQTLSConfigFromEnv(pb.DefaultPQTLSBundleDir())
}

func loadKinePQTLSConfigFromEnv(defaultDir string) (*tls.Config, bool, error) {
	certFile := strings.TrimSpace(os.Getenv("HANZO_HA_TLS_CERT"))
	keyFile := strings.TrimSpace(os.Getenv("HANZO_HA_TLS_KEY"))
	caFile := strings.TrimSpace(os.Getenv("HANZO_HA_TLS_CA"))
	autoLoaded := false

	if certFile == "" && keyFile == "" && caFile == "" {
		if c, k, ca, ok := pb.PQTLSBundleAt(defaultDir); ok {
			certFile, keyFile, caFile, autoLoaded = c, k, ca, true
		} else {
			return nil, true, kine.ErrPQConfigRequired
		}
	}
	if (certFile == "") != (keyFile == "") {
		return nil, true, fmt.Errorf("quasar kine TLS: HANZO_HA_TLS_CERT and HANZO_HA_TLS_KEY must both be set")
	}

	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	if certFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, true, fmt.Errorf("quasar kine TLS: load keypair: %w", err)
		}
		if err := validateMLDSATLSCert(cert); err != nil {
			return nil, true, fmt.Errorf("quasar kine pure-PQ TLS: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, true, fmt.Errorf("quasar kine TLS: read CA %q: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		rest := pemBytes
		found := 0
		for len(rest) > 0 {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if block.Type != "CERTIFICATE" {
				continue
			}
			parsed, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, true, fmt.Errorf("quasar kine TLS: parse CA %q: %w", caFile, err)
			}
			if err := validateMLDSACertEntry(parsed, true); err != nil {
				return nil, true, fmt.Errorf("quasar kine pure-PQ TLS: CA %q: %w", caFile, err)
			}
			pool.AddCert(parsed)
			found++
		}
		if found == 0 {
			return nil, true, fmt.Errorf("quasar kine TLS: no certificates parsed from %q", caFile)
		}
		cfg.RootCAs = pool
	}
	if sn := strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_SERVER_NAME")); sn != "" {
		cfg.ServerName = sn
	} else if autoLoaded {
		cfg.ServerName = pb.DefaultPQTLSServerName
	}
	return kine.PurePQTLSConfig(cfg), true, nil
}

var (
	// ErrQuasarQuorumLost indicates the shared hanzod Quasar Pure-PQ ZAP lease store
	// is unreachable or lost quorum; the master fails closed and refuses writes.
	ErrQuasarQuorumLost = errors.New("quasar coordinator: quorum lost (fail-closed)")
	// ErrQuasarStaleEpoch indicates a write or allocation attempted to use a
	// superseded writer lease epoch.
	ErrQuasarStaleEpoch = errors.New("quasar coordinator: stale writer epoch (fenced)")
)

// QuasarMasterState is the monotonically epoch-fenced master coordination state
// persisted in the shared Quasar authority (`<leaseKey>/state`), preserving
// allocation history (`MaxVolumeID`, `MaxFileID`, `TopologyID`) across failovers
// and fencing superseded writers.
type QuasarMasterState struct {
	Epoch               uint64                     `json:"epoch"`
	Writer              string                     `json:"writer"`
	TopologyID          string                     `json:"topology_id,omitempty"`
	MaxVolumeID         uint32                     `json:"max_volume_id"`
	MaxFileID           uint64                     `json:"max_file_id"`
	PlacementGeneration uint64                     `json:"placement_generation,omitempty"`
	UpdatedAt           time.Time                  `json:"updated_at"`
	QuasarCert          *quasarha.LeaseCertificate `json:"quasar_cert,omitempty"`
}

// QuasarStateRecord pairs a QuasarMasterState with its CAS revision.
type QuasarStateRecord struct {
	State  QuasarMasterState
	ModRev int64
	Exists bool
}

// QuasarStateStore persists fenced master allocation history in the shared
// Quasar coordination plane.
type QuasarStateStore interface {
	Load(ctx context.Context, key string) (QuasarStateRecord, error)
	Commit(ctx context.Context, key string, expectedModRev int64, next QuasarMasterState) (bool, QuasarStateRecord, error)
	Close()
}

type kineStateStore struct {
	endpoints []string
	dialFn    func(endpoints []string, dialTimeout time.Duration) (kine.KVClient, error)
	tlsConfig *tls.Config
	initErr   error
	auth      *quasarha.Authority
	fence     *ha.EpochFence

	mu     sync.Mutex
	client kine.KVClient
}

func newKineStateStore(
	endpoints []string,
	dialFn func(endpoints []string, dialTimeout time.Duration) (kine.KVClient, error),
	tlsCfg *tls.Config,
	requirePQ bool,
	purePQ bool,
	auth *quasarha.Authority,
) *kineStateStore {
	var (
		pqTLS   *tls.Config
		initErr error
	)
	if tlsCfg != nil {
		pqTLS = kine.PurePQTLSConfig(tlsCfg)
	}
	if dialFn == nil {
		if (requirePQ || purePQ) && pqTLS == nil {
			initErr = kine.ErrPQConfigRequired
		} else {
			dialFn = func(eps []string, dt time.Duration) (kine.KVClient, error) {
				if len(eps) == 0 {
					return nil, fmt.Errorf("%w: no ZAP KV endpoints configured", ErrQuasarQuorumLost)
				}
				var dialTLS *tls.Config
				if pqTLS != nil {
					dialTLS = pqTLS.Clone()
				}
				return kine.DialZAPKVClient(eps[0], dt, dialTLS)
			}
		}
	}
	return &kineStateStore{
		endpoints: append([]string(nil), endpoints...),
		dialFn:    dialFn,
		tlsConfig: pqTLS,
		initErr:   initErr,
		auth:      auth,
		fence:     ha.NewEpochFence(),
	}
}

func (s *kineStateStore) getClient() (kine.KVClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initErr != nil {
		return nil, s.initErr
	}
	if s.client != nil {
		return s.client, nil
	}
	if len(s.endpoints) == 0 {
		return nil, fmt.Errorf("%w: no kine endpoints configured", ErrQuasarQuorumLost)
	}
	cli, err := s.dialFn(s.endpoints, quasarDialTimeout)
	if err != nil {
		return nil, err
	}
	s.client = cli
	return cli, nil
}

func (s *kineStateStore) rotateAndReset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		_ = s.client.Close()
		s.client = nil
	}
	if len(s.endpoints) > 1 {
		s.endpoints = append(s.endpoints[1:], s.endpoints[0])
	}
}

func (s *kineStateStore) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		_ = s.client.Close()
		s.client = nil
	}
}

func (s *kineStateStore) Load(ctx context.Context, key string) (QuasarStateRecord, error) {
	s.mu.Lock()
	attempts := len(s.endpoints)
	s.mu.Unlock()
	if attempts < 1 {
		attempts = 1
	}
	var (
		kv  kine.KVRecord
		err error
	)
	for i := 0; i < attempts; i++ {
		if ctx.Err() != nil {
			return QuasarStateRecord{}, ctx.Err()
		}
		cli, cerr := s.getClient()
		if cerr != nil {
			if errors.Is(cerr, kine.ErrPQConfigRequired) {
				return QuasarStateRecord{}, cerr
			}
			err = cerr
			s.rotateAndReset()
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, quasarRPCTimeout)
		kv, err = cli.Get(rctx, key)
		cancel()
		if err == nil {
			break
		}
		s.rotateAndReset()
	}
	if err != nil {
		return QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, err)
	}
	if !kv.Exists || len(kv.Value) == 0 {
		return QuasarStateRecord{Exists: false}, nil
	}
	var st QuasarMasterState
	if err := json.Unmarshal(kv.Value, &st); err != nil {
		return QuasarStateRecord{}, fmt.Errorf("quasar state unmarshal %q: %w", key, err)
	}
	return QuasarStateRecord{
		State:  st,
		ModRev: kv.ModRevision,
		Exists: true,
	}, nil
}

func (s *kineStateStore) Commit(ctx context.Context, key string, expectedModRev int64, next QuasarMasterState) (bool, QuasarStateRecord, error) {
	if next.Epoch == 0 || next.Writer == "" {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: epoch and writer required", ErrQuasarStaleEpoch)
	}
	if s.auth != nil {
		if err := s.auth.VerifyLeaseCert(next.QuasarCert); err != nil {
			return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, err)
		}
	}
	// Monotonic high-water fence check before submitting Txn.
	if err := s.fence.Validate(ha.Lease{
		Key:   key,
		Owner: ha.Member{ID: next.Writer, Addr: next.Writer},
		Round: ha.Round(next.Epoch),
	}); err != nil {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, err)
	}

	cur, err := s.Load(ctx, key)
	if err != nil {
		return false, QuasarStateRecord{}, err
	}
	if cur.Exists {
		if next.Epoch < cur.State.Epoch || (next.Epoch == cur.State.Epoch && next.Writer != cur.State.Writer) {
			_ = s.fence.Admit(ha.Lease{
				Key:   key,
				Owner: ha.Member{ID: cur.State.Writer, Addr: cur.State.Writer},
				Round: ha.Round(cur.State.Epoch),
			})
			return false, cur, fmt.Errorf("%w: state epoch %d < committed %d (writer=%s)", ErrQuasarStaleEpoch, next.Epoch, cur.State.Epoch, cur.State.Writer)
		}
		if cur.ModRev != expectedModRev {
			return false, cur, nil
		}
	} else if expectedModRev != 0 {
		return false, QuasarStateRecord{Exists: false}, nil
	}

	payload, err := json.Marshal(next)
	if err != nil {
		return false, QuasarStateRecord{}, err
	}
	cli, err := s.getClient()
	if err != nil {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, err)
	}
	rctx, cancel := context.WithTimeout(ctx, quasarRPCTimeout)
	defer cancel()
	var (
		succeeded bool
		curKV     kine.KVRecord
	)
	if expectedModRev == 0 {
		succeeded, curKV, err = cli.Create(rctx, key, payload)
	} else {
		succeeded, curKV, err = cli.CompareAndSwap(rctx, key, expectedModRev, payload)
	}
	if err != nil {
		s.rotateAndReset()
		return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, err)
	}
	if succeeded {
		_ = s.fence.Admit(ha.Lease{
			Key:   key,
			Owner: ha.Member{ID: next.Writer, Addr: next.Writer},
			Round: ha.Round(next.Epoch),
		})
		modRev := expectedModRev + 1
		if curKV.ModRevision > 0 {
			modRev = curKV.ModRevision
		}
		return true, QuasarStateRecord{State: next, ModRev: modRev, Exists: true}, nil
	}
	if curKV.Exists && len(curKV.Value) > 0 {
		var latestState QuasarMasterState
		if uerr := json.Unmarshal(curKV.Value, &latestState); uerr == nil {
			return false, QuasarStateRecord{State: latestState, ModRev: curKV.ModRevision, Exists: true}, nil
		}
	}
	latest, lerr := s.Load(ctx, key)
	if lerr != nil {
		return false, QuasarStateRecord{}, lerr
	}
	return false, latest, nil
}

// MemoryQuasarStateStore is an in-memory, epoch-fenced QuasarStateStore for
// multi-master failover & fencing qualification tests (e.g. with QuorumStore).
type MemoryQuasarStateStore struct {
	mu      sync.Mutex
	rev     int64
	records map[string]QuasarStateRecord
	auth    *quasarha.Authority
	fence   *ha.EpochFence
	failErr error
}

// NewMemoryQuasarStateStore creates a fenced in-memory QuasarStateStore.
func NewMemoryQuasarStateStore(auth *quasarha.Authority) *MemoryQuasarStateStore {
	return &MemoryQuasarStateStore{
		records: make(map[string]QuasarStateRecord),
		auth:    auth,
		fence:   ha.NewEpochFence(),
	}
}

// SetFailErr injects or clears a quorum outage error on the state store.
func (m *MemoryQuasarStateStore) SetFailErr(err error) {
	m.mu.Lock()
	m.failErr = err
	m.mu.Unlock()
}

func (m *MemoryQuasarStateStore) Close() {}

func (m *MemoryQuasarStateStore) Load(ctx context.Context, key string) (QuasarStateRecord, error) {
	if err := ctx.Err(); err != nil {
		return QuasarStateRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failErr != nil {
		return QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, m.failErr)
	}
	rec, ok := m.records[key]
	if !ok {
		return QuasarStateRecord{Exists: false}, nil
	}
	return rec, nil
}

func (m *MemoryQuasarStateStore) Commit(ctx context.Context, key string, expectedModRev int64, next QuasarMasterState) (bool, QuasarStateRecord, error) {
	if err := ctx.Err(); err != nil {
		return false, QuasarStateRecord{}, err
	}
	if next.Epoch == 0 || next.Writer == "" {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: epoch and writer required", ErrQuasarStaleEpoch)
	}
	if m.auth != nil {
		if err := m.auth.VerifyLeaseCert(next.QuasarCert); err != nil {
			return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failErr != nil {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, m.failErr)
	}
	if err := m.fence.Validate(ha.Lease{
		Key:   key,
		Owner: ha.Member{ID: next.Writer, Addr: next.Writer},
		Round: ha.Round(next.Epoch),
	}); err != nil {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, err)
	}
	cur, exists := m.records[key]
	if exists {
		if next.Epoch < cur.State.Epoch || (next.Epoch == cur.State.Epoch && next.Writer != cur.State.Writer) {
			return false, cur, fmt.Errorf("%w: state epoch %d < committed %d", ErrQuasarStaleEpoch, next.Epoch, cur.State.Epoch)
		}
		if cur.ModRev != expectedModRev {
			return false, cur, nil
		}
	} else if expectedModRev != 0 {
		return false, QuasarStateRecord{Exists: false}, nil
	}

	_ = m.fence.Admit(ha.Lease{
		Key:   key,
		Owner: ha.Member{ID: next.Writer, Addr: next.Writer},
		Round: ha.Round(next.Epoch),
	})
	m.rev++
	rec := QuasarStateRecord{State: next, ModRev: m.rev, Exists: true}
	m.records[key] = rec
	return true, rec, nil
}

// QuasarCoordinatorConfig configures a zero-Raft Quasar-backed topology.Coordinator
// over hanzoai/ha (kine.Store -> lease.Elector -> adapters.S3Coordinator).
type QuasarCoordinatorConfig struct {
	Topo            *topology.Topology
	Self            pb.ServerAddress
	Peers           []pb.ServerAddress
	Endpoints       []string
	HanzodEndpoints []string
	HanzodToken     string
	HanzodTokenFile string
	Store           lease.Store
	StateStore      QuasarStateStore
	KineDial        func(endpoints []string, dialTimeout time.Duration) (kine.KVClient, error)
	KineTLSConfig   *tls.Config
	KineRequirePQ   bool
	KinePurePQ      bool
	LeaseKey        string
	LeaseTTL        time.Duration
	RenewInterval   time.Duration
	TakeoverJitter  time.Duration
	Authority       *quasarha.Authority
	ProbeHealth     func(ctx context.Context, m ha.Member) bool
	OnDemote        func()
	Now             func() time.Time
}

// QuasarCoordinator replaces HashiCorp Raft and advisory lowest-address pinning
// with linearizable, monotonically epoch-fenced master election and shared
// allocation history backed by hanzoai/ha over shared hanzod Quasar Pure-PQ ZAP (:9182).
type QuasarCoordinator struct {
	topo          *topology.Topology
	store         lease.Store
	stateStore    QuasarStateStore
	ownsState     bool
	leaseKey      string
	stateKey      string
	elector       *lease.Elector
	s3Coord       *adapters.S3Coordinator
	authority     *quasarha.Authority
	ownedKine     *kine.Store
	ownedHanzod   *HanzodStore
	renewInterval time.Duration
	now           func() time.Time

	allocMu sync.Mutex

	runMu    sync.Mutex // taken before allocMu
	run      fileRun
	reserved atomic.Uint64 // reservations that have ended, either way
	runErr   error         // how the last one ended

	mu                  sync.RWMutex
	self                pb.ServerAddress
	members             []pb.ServerAddress
	writer              pb.ServerAddress
	isWriter            bool
	activeLease         *lease.WriterLease
	epoch               uint64
	maxFileID           uint64
	seenFileID          uint64 // the highest id reported from outside
	placementGeneration uint64
	lastErr             error
	started             bool
	stopped             bool
	cancel              context.CancelFunc
	wg                  sync.WaitGroup
}

var _ topology.Coordinator = (*QuasarCoordinator)(nil)

// fileRun is a run of file ids committed to the shared record and not handed out
// yet. It belongs to the epoch it was committed under: a writer of a later epoch
// starts behind it, so an id is unique whoever hands it out and whenever.
type fileRun struct {
	epoch     uint64
	next, end uint64 // next to hand out; end is past the last
}

// NewQuasarCoordinator constructs a zero-Raft Quasar master coordinator.
func NewQuasarCoordinator(cfg QuasarCoordinatorConfig) (*QuasarCoordinator, error) {
	if cfg.Topo == nil {
		return nil, fmt.Errorf("quasar coordinator: topology is required")
	}
	if cfg.Self == "" {
		return nil, fmt.Errorf("quasar coordinator: self address is required")
	}
	spec := CanonicalS3DataPlane()
	if cfg.Authority != nil && cfg.Authority.Domain() != spec.Domain {
		return nil, fmt.Errorf("%w: s3 coordinator requires domain %q, got %q",
			quasarha.ErrCertInvalid, spec.Domain, cfg.Authority.Domain())
	}
	leaseKey := strings.TrimSpace(cfg.LeaseKey)
	if leaseKey == "" {
		leaseKey = spec.LeaseKey
	}
	stateKey := leaseKey + quasarStateSuffix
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
		store       lease.Store
		ownedKine   *kine.Store
		ownedHanzod *HanzodStore
		stateStore  = cfg.StateStore
		ownsState   bool
	)
	hanzodEps := cfg.HanzodEndpoints
	if len(hanzodEps) == 0 && len(cfg.Endpoints) > 0 && IsHanzodEndpoint(cfg.Endpoints[0]) {
		hanzodEps = cfg.Endpoints
	}
	if cfg.Store != nil {
		store = cfg.Store
	} else if len(hanzodEps) > 0 {
		hs, err := NewHanzodStore(HanzodStoreConfig{
			Endpoints: hanzodEps,
			Service:   defaultHanzodService,
			Token:     cfg.HanzodToken,
			TokenFile: cfg.HanzodTokenFile,
			TLSConfig: cfg.KineTLSConfig,
			RequirePQ: cfg.KineRequirePQ,
			PurePQ:    cfg.KinePurePQ,
			Authority: cfg.Authority,
		})
		if err != nil {
			return nil, fmt.Errorf("quasar coordinator: %w", err)
		}
		ownedHanzod = hs
		store = hs
		if stateStore == nil {
			stateStore = hs
			ownsState = false
		}
	} else if len(cfg.Endpoints) > 0 {
		if cfg.KineTLSConfig == nil && cfg.KineDial == nil {
			return nil, fmt.Errorf("quasar coordinator: %w", kine.ErrPQConfigRequired)
		}
		if cfg.KineTLSConfig != nil {
			for _, cert := range cfg.KineTLSConfig.Certificates {
				if err := validateMLDSATLSCert(cert); err != nil {
					return nil, fmt.Errorf("quasar coordinator: %w", err)
				}
			}
		}
		ownedKine = kine.NewStore(kine.Config{
			Endpoints: cfg.Endpoints,
			TLSConfig: cfg.KineTLSConfig,
			RequirePQ: true,
			PurePQ:    true,
			Dial:      cfg.KineDial,
		})
		store = ownedKine
		if stateStore == nil {
			stateStore = newKineStateStore(cfg.Endpoints, cfg.KineDial, cfg.KineTLSConfig, true, true, cfg.Authority)
			ownsState = true
		}
	} else {
		return nil, fmt.Errorf("quasar coordinator: either Store or Endpoints (Pure-PQ ZAP :9182) is required")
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
		if ownedHanzod != nil {
			ownedHanzod.Close()
		}
		if ownsState && stateStore != nil {
			stateStore.Close()
		}
		return nil, fmt.Errorf("quasar coordinator elector: %w", err)
	}

	s3Coord, err := adapters.NewS3Coordinator(elector, cfg.Authority)
	if err != nil {
		if ownedKine != nil {
			ownedKine.Close()
		}
		if ownedHanzod != nil {
			ownedHanzod.Close()
		}
		if ownsState && stateStore != nil {
			stateStore.Close()
		}
		return nil, fmt.Errorf("quasar coordinator adapter: %w", err)
	}
	if cfg.OnDemote != nil {
		s3Coord.WithDemoteHook(cfg.OnDemote)
	}

	return &QuasarCoordinator{
		topo:          cfg.Topo,
		store:         store,
		stateStore:    stateStore,
		ownsState:     ownsState,
		leaseKey:      leaseKey,
		stateKey:      stateKey,
		elector:       elector,
		s3Coord:       s3Coord,
		authority:     cfg.Authority,
		ownedKine:     ownedKine,
		ownedHanzod:   ownedHanzod,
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

// LeaseKey returns the canonical Quasar lease key governing this coordinator
// (defaulting to adapters.DataPlaneByName("s3").LeaseKey = "/hanzo/ha/s3/master").
func (c *QuasarCoordinator) LeaseKey() string {
	return c.leaseKey
}

// KineTLSConfig returns a clone of the PQ-pinned TLS configuration active
// on the underlying ZAP store, or nil if no TLS configuration was supplied.
func (c *QuasarCoordinator) KineTLSConfig() *tls.Config {
	if c.ownedKine != nil {
		return c.ownedKine.TLSConfig()
	}
	if c.ownedHanzod != nil && c.ownedHanzod.zapTLS != nil {
		return c.ownedHanzod.zapTLS.Clone()
	}
	return nil
}

// DemoteOnQuorumLoss immediately revokes local S3 writer authority and invokes
// adapters.S3Coordinator.DemoteOnQuorumLoss() so a partitioned master fails
// closed. Returns true if write authority transitioned from active to demoted.
func (c *QuasarCoordinator) DemoteOnQuorumLoss() bool {
	c.mu.Lock()
	wasWriter := c.isWriter
	c.stepDownLocked("")
	c.mu.Unlock()
	demoted := c.s3Coord.DemoteOnQuorumLoss()
	return wasWriter || demoted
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

	c.s3Coord.DemoteOnQuorumLoss()
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
	if c.ownedKine != nil {
		c.ownedKine.Close()
	}
	if c.ownedHanzod != nil {
		c.ownedHanzod.Close()
	}
	if c.ownsState && c.stateStore != nil {
		c.stateStore.Close()
	}
}

func (c *QuasarCoordinator) reconcileLoop(ctx context.Context) {
	defer c.wg.Done()
	ticker := time.NewTicker(c.renewInterval)
	defer ticker.Stop()
	was := c.IsWriter()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			began := time.Now()
			dec, err := c.Reconcile(ctx)
			switch is := c.IsWriter(); {
			case is != was:
				glog.Warningf("master writer=%t epoch=%d after %s: %s, %v", is, c.FencingEpoch(), time.Since(began).Round(time.Millisecond), dec.Source, err)
				was = is
			case err != nil:
				glog.Warningf("master lease not renewed after %s, writer=%t until %s: %v", time.Since(began).Round(time.Millisecond), is, dec.Lease.ExpiresAt.Format(time.TimeOnly), err)
			}
		}
	}
}

// Reconcile performs one atomic Quasar lease reconciliation step against the
// shared store, adopting shared allocation history and updating local writer
// authority and monotonic epoch fencing. On quorum loss or stale lease it fails closed.
func (c *QuasarCoordinator) Reconcile(ctx context.Context) (lease.Decision, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dec, err := c.elector.Reconcile(ctx)

	var (
		sharedRec QuasarStateRecord
		stateErr  error
	)
	if err == nil && c.stateStore != nil {
		sharedRec, stateErr = c.stateStore.Load(ctx, c.stateKey)
		if stateErr == nil && sharedRec.Exists && sharedRec.State.QuasarCert != nil && c.authority != nil {
			if verr := c.authority.VerifyLeaseCert(sharedRec.State.QuasarCert); verr != nil {
				stateErr = fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, verr)
			}
		}
	}

	var demote bool
	c.mu.Lock()
	defer func() {
		c.mu.Unlock()
		if demote {
			c.s3Coord.DemoteOnQuorumLoss()
		}
	}()

	if c.stopped {
		c.isWriter = false
		c.activeLease = nil
		demote = true
		return lease.Decision{WriteAuthorized: false, Source: "stopped"}, ErrQuasarQuorumLost
	}

	if err != nil && dec.QuorumDegraded && c.standsLocked() {
		// The store did not answer. The lease it granted still stands: nobody else can
		// take it before it runs out, and this writer stops by itself when it does.
		c.lastErr = err
		return lease.Decision{Lease: *c.activeLease, WriteAuthorized: true, QuorumDegraded: true, Source: "lease-stands"},
			fmt.Errorf("%w: %v", ErrQuasarQuorumLost, err)
	}
	if err != nil {
		// Fail closed on store/quorum/cert/epoch errors: revoke local writer authority.
		c.isWriter = false
		c.activeLease = nil
		c.lastErr = err
		demote = true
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

	if stateErr != nil && errors.Is(stateErr, ErrQuasarQuorumLost) && c.standsLocked() &&
		dec.WriteAuthorized && dec.Lease.Epoch == c.activeLease.Epoch {
		// Renewed, and only the shared record could not be read. This writer is the one
		// that writes it, so it has nothing to learn from it before its next change.
		renewed := dec.Lease
		c.activeLease = &renewed
		c.lastErr = stateErr
		return dec, stateErr
	}
	if stateErr != nil {
		c.isWriter = false
		c.activeLease = nil
		c.writer = ""
		c.lastErr = stateErr
		demote = true
		return lease.Decision{WriteAuthorized: false, QuorumDegraded: true, Source: "quasar-state-load-fail-closed"}, stateErr
	}

	if sharedRec.Exists {
		c.adoptSharedStateLocked(sharedRec.State)
		if sharedRec.State.Epoch > c.epoch {
			c.epoch = sharedRec.State.Epoch
		}
	}
	if dec.Lease.Epoch > c.epoch {
		c.epoch = dec.Lease.Epoch
	}

	if !dec.WriteAuthorized {
		if c.isWriter {
			demote = true
		}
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

	// If shared state already moved to a higher epoch held by another writer, fail closed.
	if sharedRec.Exists && (sharedRec.State.Epoch > dec.Lease.Epoch ||
		(sharedRec.State.Epoch == dec.Lease.Epoch && sharedRec.State.Writer != "" && sharedRec.State.Writer != dec.Lease.Node)) {
		c.isWriter = false
		c.activeLease = nil
		c.writer = pb.ServerAddress(sharedRec.State.Writer)
		demote = true
		return lease.Decision{
			Lease:           dec.Lease,
			WriteAuthorized: false,
			Source:          "fenced-by-shared-state-epoch",
		}, fmt.Errorf("%w: lease epoch %d superseded by shared state epoch %d", ErrQuasarStaleEpoch, dec.Lease.Epoch, sharedRec.State.Epoch)
	}

	// Verify Quasar PQ cert (when configured) and advance monotonic EpochFence.
	if fenceErr := c.s3Coord.VerifyMetadataWrite(dec.Lease); fenceErr != nil {
		c.isWriter = false
		c.activeLease = nil
		c.writer = ""
		c.lastErr = fenceErr
		demote = true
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
	c.lastErr = nil
	if !wasWriter {
		c.topo.SetLastLeaderChangeTime(c.now())
	}
	return dec, nil
}

func (c *QuasarCoordinator) adoptSharedStateLocked(st QuasarMasterState) {
	if st.MaxVolumeID > 0 {
		c.topo.UpAdjustMaxVolumeId(needle.VolumeId(st.MaxVolumeID))
	}
	if st.MaxFileID > 0 {
		if st.MaxFileID > c.maxFileID {
			c.maxFileID = st.MaxFileID
		}
		c.topo.Sequence.SetMax(st.MaxFileID)
	}
	if st.TopologyID != "" && c.topo.GetTopologyId() == "" {
		c.topo.SetTopologyId(st.TopologyID)
	}
	if st.PlacementGeneration > c.placementGeneration {
		c.placementGeneration = st.PlacementGeneration
	}
}

// ObserveLease verifies and admits an out-of-band WriterLease into the local
// monotonic fence, immediately fencing this node if a higher epoch exists.
func (c *QuasarCoordinator) ObserveLease(wl lease.WriterLease) error {
	var demote bool
	c.mu.Lock()
	defer func() {
		c.mu.Unlock()
		if demote {
			c.s3Coord.DemoteOnQuorumLoss()
		}
	}()
	if err := c.s3Coord.VerifyMetadataWrite(wl); err != nil {
		return fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, err)
	}
	if wl.Epoch > c.epoch {
		c.epoch = wl.Epoch
	}
	if wl.Node != string(c.self) {
		if c.isWriter {
			demote = true
		}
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
	wasWriter := c.isWriter
	wl, err := c.verifyWriteLocked()
	demote := wasWriter && !c.isWriter
	c.mu.Unlock()
	if demote {
		c.s3Coord.DemoteOnQuorumLoss()
	}
	return wl, err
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

// standsLocked reports whether this master holds a lease that has not run out.
func (c *QuasarCoordinator) standsLocked() bool {
	return !c.stopped && c.isWriter && c.activeLease != nil && c.now().UTC().Before(c.activeLease.ExpiresAt)
}

func (c *QuasarCoordinator) stepDownLocked(newWriter pb.ServerAddress) {
	c.isWriter = false
	c.activeLease = nil
	c.writer = newWriter
}

func (c *QuasarCoordinator) selfAddr() pb.ServerAddress {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.self
}

// verifyAuthorityAndMutateState verifies that the shared Quasar lease store has
// NOT superseded this writer's epoch and atomically commits any state mutation
// via fenced CAS before local state is exposed.
func (c *QuasarCoordinator) verifyAuthorityAndMutateState(
	ctx context.Context,
	mutate func(cur QuasarMasterState) (QuasarMasterState, error),
) (QuasarMasterState, error) {
	wl, err := c.VerifyWrite()
	if err != nil {
		return QuasarMasterState{}, err
	}
	selfAddr := c.selfAddr()

	// Verify live lease epoch in the shared Quasar store so a superseded writer
	// whose local TTL hasn't expired yet is STILL immediately fenced.
	if c.store != nil {
		lrec, lerr := c.store.Get(ctx, c.leaseKey)
		if lerr != nil {
			// This change fails. The lease ends when it runs out, not here.
			return QuasarMasterState{}, fmt.Errorf("%w: %w: %v", topology.ErrNotWriter, ErrQuasarQuorumLost, lerr)
		}
		if !lrec.Exists || lrec.Lease.Node != string(selfAddr) || lrec.Lease.Epoch > wl.Epoch {
			c.mu.Lock()
			if lrec.Exists && lrec.Lease.Epoch > c.epoch {
				c.epoch = lrec.Lease.Epoch
			}
			var nextWriter pb.ServerAddress
			if lrec.Exists && lrec.Lease.Addr != "" && c.now().UTC().Before(lrec.Lease.ExpiresAt) {
				nextWriter = pb.ServerAddress(lrec.Lease.Addr)
			}
			c.stepDownLocked(nextWriter)
			c.mu.Unlock()
			c.s3Coord.DemoteOnQuorumLoss()
			return QuasarMasterState{}, fmt.Errorf("%w: %w: superseded on lease key (held=%q epoch=%d, self=%q epoch=%d)",
				topology.ErrNotWriter, ErrQuasarStaleEpoch, lrec.Lease.Node, lrec.Lease.Epoch, selfAddr, wl.Epoch)
		}
	}

	if c.stateStore == nil {
		c.mu.RLock()
		cur := QuasarMasterState{
			Epoch:       wl.Epoch,
			Writer:      string(selfAddr),
			TopologyID:  c.topo.GetTopologyId(),
			MaxVolumeID: uint32(c.topo.GetMaxVolumeId()),
			MaxFileID:   c.maxFileID,
			UpdatedAt:   c.now().UTC(),
			QuasarCert:  wl.QuasarCert,
		}
		c.mu.RUnlock()
		return mutate(cur)
	}

	const maxCASAttempts = 4
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		rec, rerr := c.stateStore.Load(ctx, c.stateKey)
		if rerr != nil {
			return QuasarMasterState{}, fmt.Errorf("%w: %w", topology.ErrNotWriter, rerr)
		}
		if rec.Exists && (rec.State.Epoch > wl.Epoch || (rec.State.Epoch == wl.Epoch && rec.State.Writer != "" && rec.State.Writer != string(selfAddr))) {
			c.mu.Lock()
			if rec.State.Epoch > c.epoch {
				c.epoch = rec.State.Epoch
			}
			c.stepDownLocked(pb.ServerAddress(rec.State.Writer))
			c.mu.Unlock()
			c.s3Coord.DemoteOnQuorumLoss()
			return QuasarMasterState{}, fmt.Errorf("%w: %w: state epoch %d > writer epoch %d",
				topology.ErrNotWriter, ErrQuasarStaleEpoch, rec.State.Epoch, wl.Epoch)
		}

		var base QuasarMasterState
		if rec.Exists {
			base = rec.State
			c.mu.Lock()
			c.adoptSharedStateLocked(base)
			c.mu.Unlock()
		}
		c.mu.RLock()
		if uint32(c.topo.GetMaxVolumeId()) > base.MaxVolumeID {
			base.MaxVolumeID = uint32(c.topo.GetMaxVolumeId())
		}
		if c.maxFileID > base.MaxFileID {
			base.MaxFileID = c.maxFileID
		}
		if base.TopologyID == "" {
			base.TopologyID = c.topo.GetTopologyId()
		}
		c.mu.RUnlock()

		next, merr := mutate(base)
		if merr != nil {
			return QuasarMasterState{}, merr
		}
		next.Epoch = wl.Epoch
		next.Writer = string(selfAddr)
		next.UpdatedAt = c.now().UTC()
		next.QuasarCert = wl.QuasarCert

		ok, latest, cerr := c.stateStore.Commit(ctx, c.stateKey, rec.ModRev, next)
		if cerr != nil {
			if errors.Is(cerr, ErrQuasarStaleEpoch) {
				c.mu.Lock()
				var nw pb.ServerAddress
				if latest.Exists {
					if latest.State.Epoch > c.epoch {
						c.epoch = latest.State.Epoch
					}
					nw = pb.ServerAddress(latest.State.Writer)
				}
				c.stepDownLocked(nw)
				c.mu.Unlock()
				c.s3Coord.DemoteOnQuorumLoss()
			}
			return QuasarMasterState{}, fmt.Errorf("%w: %w", topology.ErrNotWriter, cerr)
		}
		if ok {
			return next, nil
		}
	}
	return QuasarMasterState{}, fmt.Errorf("%w: %w: CAS contention on shared Quasar state", topology.ErrNotWriter, ErrQuasarStaleEpoch)
}

// PlacementGeneration returns the highest monotonically committed placement
// generation observed under the shared Quasar authority.
func (c *QuasarCoordinator) PlacementGeneration() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.placementGeneration
}

// ErrPlacementGenerationConflict indicates a conditional placement publication
// targeted a stale placement generation.
var ErrPlacementGenerationConflict = errors.New("quasar coordinator: placement generation conflict")

// CommitPlacementGeneration conditionally publishes placement generation
// expectedGen+1 through the shared Quasar authority iff this master holds an
// active, unfenced Quasar writer lease and the committed generation still
// equals expectedGen.
func (c *QuasarCoordinator) CommitPlacementGeneration(ctx context.Context, expectedGen uint64) (uint64, uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.allocMu.Lock()
	defer c.allocMu.Unlock()

	var nextGen uint64
	st, err := c.verifyAuthorityAndMutateState(ctx, func(cur QuasarMasterState) (QuasarMasterState, error) {
		if cur.PlacementGeneration != expectedGen {
			return cur, fmt.Errorf("%w: expected %d, committed %d", ErrPlacementGenerationConflict, expectedGen, cur.PlacementGeneration)
		}
		nextGen = cur.PlacementGeneration + 1
		cur.PlacementGeneration = nextGen
		return cur, nil
	})
	if err != nil {
		return 0, 0, err
	}
	c.mu.Lock()
	if nextGen > c.placementGeneration {
		c.placementGeneration = nextGen
	}
	c.mu.Unlock()
	return nextGen, st.Epoch, nil
}

// AuthorizeProtectedMutation verifies live Quasar writer authority (and epoch
// fencing) before executing any protected master RPC or state mutation.
func (c *QuasarCoordinator) AuthorizeProtectedMutation(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// This commits the shared record like an allocation does, so it takes its
	// turn with them: callers of one master that race each other use up the
	// attempts below and are refused as if another writer had fenced them.
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	st, err := c.verifyAuthorityAndMutateState(ctx, func(cur QuasarMasterState) (QuasarMasterState, error) {
		return cur, nil
	})
	if err != nil {
		return 0, err
	}
	return st.Epoch, nil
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
	demote := false
	if c.activeLease != nil && !c.now().UTC().Before(c.activeLease.ExpiresAt) {
		demote = c.isWriter
		c.isWriter = false
		c.activeLease = nil
		if c.writer == c.self {
			c.writer = ""
		}
	}
	c.mu.Unlock()
	if demote {
		c.s3Coord.DemoteOnQuorumLoss()
	}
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
// volume IDs through the shared Quasar authority iff this master holds an active,
// unfenced Quasar writer lease.
func (c *QuasarCoordinator) AllocateVolumeId(count uint64) (start, end needle.VolumeId, err error) {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()

	if count == 0 {
		count = 1
	}
	var allocStart, allocEnd needle.VolumeId
	_, err = c.verifyAuthorityAndMutateState(context.Background(), func(cur QuasarMasterState) (QuasarMasterState, error) {
		allocStart = needle.VolumeId(cur.MaxVolumeID) + 1
		allocEnd = needle.VolumeId(cur.MaxVolumeID) + needle.VolumeId(count)
		cur.MaxVolumeID = uint32(allocEnd)
		return cur, nil
	})
	if err != nil {
		return 0, 0, err
	}
	c.topo.UpAdjustMaxVolumeId(allocEnd)
	return allocStart, allocEnd, nil
}

// NextFileId hands out `count` file ids iff this master holds an active, unfenced
// Quasar writer lease. They come from a run it committed to the shared record
// before; only an empty run asks the store, once for everybody who waits for it.
func (c *QuasarCoordinator) NextFileId(count uint64) (uint64, error) {
	if count == 0 {
		count = 1
	}
	before := c.reserved.Load()
	c.runMu.Lock()
	defer c.runMu.Unlock()

	wl, err := c.VerifyWrite()
	if err != nil {
		return 0, err
	}
	c.mu.RLock()
	seen := c.seenFileID
	c.mu.RUnlock()
	if c.run.next <= seen {
		c.run.next = min(seen+1, c.run.end)
	}
	if c.run.epoch != wl.Epoch || c.run.end-c.run.next < count {
		if c.reserved.Load() != before && c.runErr != nil {
			return 0, c.runErr // asked for while this caller waited
		}
		c.runErr = c.reserveFileIDs(count)
		c.reserved.Add(1)
		if c.runErr != nil {
			return 0, c.runErr
		}
	}
	start := c.run.next
	c.run.next += count
	c.topo.Sequence.SetMax(start + count - 1)
	return start, nil
}

// reserveFileIDs commits a fresh run of at least count file ids. What is left of the
// old run is skipped. The caller holds runMu.
func (c *QuasarCoordinator) reserveFileIDs(count uint64) error {
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	size := max(count, fileIDRun)
	var start uint64
	st, err := c.verifyAuthorityAndMutateState(context.Background(), func(cur QuasarMasterState) (QuasarMasterState, error) {
		start = cur.MaxFileID + 1
		cur.MaxFileID += size
		return cur, nil
	})
	if err != nil {
		return err
	}
	c.run = fileRun{epoch: st.Epoch, next: start, end: start + size}
	c.mu.Lock()
	c.maxFileID = max(c.maxFileID, start+size-1)
	c.mu.Unlock()
	return nil
}

// ObserveMaxVolumeId raises the local volume ID allocation floor from heartbeats/recovery.
func (c *QuasarCoordinator) ObserveMaxVolumeId(vid needle.VolumeId) {
	c.topo.UpAdjustMaxVolumeId(vid)
}

// ObserveMaxFileId raises the local file ID floor from heartbeats/recovery.
func (c *QuasarCoordinator) ObserveMaxFileId(v uint64) {
	c.mu.Lock()
	c.maxFileID = max(c.maxFileID, v)
	c.seenFileID = max(c.seenFileID, v)
	c.mu.Unlock()
	c.topo.Sequence.SetMax(v)
}

// EnsureTopologyId mints or adopts the cluster topology UUID through the shared
// Quasar authority iff this master holds the active Quasar writer lease.
func (c *QuasarCoordinator) EnsureTopologyId() (string, error) {
	if id := c.topo.GetTopologyId(); id != "" {
		return id, nil
	}
	c.allocMu.Lock()
	defer c.allocMu.Unlock()
	if id := c.topo.GetTopologyId(); id != "" {
		return id, nil
	}
	var minted string
	_, err := c.verifyAuthorityAndMutateState(context.Background(), func(cur QuasarMasterState) (QuasarMasterState, error) {
		if cur.TopologyID != "" {
			minted = cur.TopologyID
			return cur, nil
		}
		minted = uuid.New().String()
		cur.TopologyID = minted
		return cur, nil
	})
	if err != nil {
		return "", nil
	}
	if minted != "" && c.topo.GetTopologyId() == "" {
		c.topo.SetTopologyId(minted)
	}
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

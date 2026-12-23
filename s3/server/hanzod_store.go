package s3server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/ha"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	"hanzo.ai/ha/quasarha"
)

const (
	defaultHanzodLeaseTimeout = 3 * time.Second
	maxHanzodLeaseRespBytes   = 256 * 1024
	defaultHanzodService      = "s3"
)

// IsHanzodEndpoint reports whether ep targets hanzod's native `/v1/ha/leases`
// HTTP API (`:3690` or `/v1/ha` path) rather than a legacy `:2379` kine/etcd port.
func IsHanzodEndpoint(ep string) bool {
	trimmed := strings.TrimSpace(ep)
	if trimmed == "" {
		return false
	}
	if isZAPSchemeEndpoint(trimmed) {
		return true
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	if u.Port() == "3690" {
		return true
	}
	return strings.HasPrefix(u.Path, "/v1/ha")
}

// HanzodStoreConfig configures a native hanzod Quasar HA lease + master-state
// store backed by hanzod's `/v1/ha/leases` endpoints.
type HanzodStoreConfig struct {
	Endpoints  []string
	Service    string
	Token      string
	TokenFile  string
	TLSConfig  *tls.Config
	RequirePQ  bool
	PurePQ     bool
	RPCTimeout time.Duration
	HTTPClient *http.Client
	Authority  *quasarha.Authority
}

// HanzodStore implements both hanzo.ai/ha/lease.Store (for `/hanzo/ha/s3/master`)
// and QuasarStateStore (for `/hanzo/ha/s3/master/state`) directly against hanzod's
// native Quasar HA HTTP endpoints with zero etcd/kine :2379 side-channel.
type HanzodStore struct {
	endpoints []string
	service   string
	token     string
	tokenFile string
	timeout   time.Duration
	client    *http.Client
	useZAP    bool
	zapTLS    *tls.Config
	nodeID    string
	auth      *quasarha.Authority
	fence     *ha.EpochFence

	mu     sync.Mutex
	idx    int
	corrID atomic.Uint32

	connMu      sync.Mutex
	zapConn     net.Conn
	zapConnAddr string
}

var (
	_ lease.Store      = (*HanzodStore)(nil)
	_ QuasarStateStore = (*HanzodStore)(nil)
)

// NewHanzodStore constructs a HanzodStore enforcing PQ TLS policy when required.
func NewHanzodStore(cfg HanzodStoreConfig) (*HanzodStore, error) {
	useZAP := false
	var eps []string
	for _, raw := range cfg.Endpoints {
		ep := strings.TrimSpace(raw)
		if ep == "" {
			continue
		}
		if isZAPSchemeEndpoint(ep) {
			useZAP = true
			eps = append(eps, normalizeS3ZAPEndpoint(ep))
			continue
		}
		if !strings.Contains(ep, "://") {
			ep = "http://" + ep
		}
		ep = strings.TrimRight(ep, "/")
		ep = strings.TrimSuffix(ep, "/v1/ha/leases")
		ep = strings.TrimSuffix(ep, "/v1/ha")
		eps = append(eps, ep)
	}
	if len(eps) == 0 {
		return nil, fmt.Errorf("%w: hanzod endpoints are required", lease.ErrInvalidConfig)
	}
	if cfg.TLSConfig == nil && cfg.HTTPClient == nil {
		return nil, kine.ErrPQConfigRequired
	}
	if cfg.TLSConfig != nil {
		for _, cert := range cfg.TLSConfig.Certificates {
			if err := validateMLDSATLSCert(cert); err != nil {
				return nil, err
			}
		}
	}
	timeout := cfg.RPCTimeout
	if timeout <= 0 {
		timeout = defaultHanzodLeaseTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		tr := &http.Transport{
			MaxIdleConns:        8,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     60 * time.Second,
		}
		if cfg.TLSConfig != nil {
			tr.TLSClientConfig = kine.PurePQTLSConfig(cfg.TLSConfig)
		}
		client = &http.Client{
			Transport: tr,
			Timeout:   timeout,
		}
	}
	service := strings.TrimSpace(cfg.Service)
	if service == "" {
		service = defaultHanzodService
	}
	var zapTLS *tls.Config
	if useZAP {
		if cfg.TLSConfig == nil {
			return nil, kine.ErrPQConfigRequired
		}
		zapTLS = kine.PurePQTLSConfig(cfg.TLSConfig)
	}
	return &HanzodStore{
		endpoints: eps,
		service:   service,
		token:     strings.TrimSpace(cfg.Token),
		tokenFile: strings.TrimSpace(cfg.TokenFile),
		timeout:   timeout,
		client:    client,
		useZAP:    useZAP,
		zapTLS:    zapTLS,
		nodeID:    s3ZAPNodeID(),
		auth:      cfg.Authority,
		fence:     ha.NewEpochFence(),
	}, nil
}

func (s *HanzodStore) Close() {
	s.connMu.Lock()
	s.closeZAPConnLocked()
	s.connMu.Unlock()
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
}

func (s *HanzodStore) bearer() (string, error) {
	if s.tokenFile != "" {
		raw, err := os.ReadFile(s.tokenFile)
		if err != nil {
			return "", fmt.Errorf("hanzod store token file: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return s.token, nil
}

func (s *HanzodStore) orderedEndpoints() []string {
	s.mu.Lock()
	start := s.idx % len(s.endpoints)
	s.mu.Unlock()
	out := make([]string, len(s.endpoints))
	for i := range s.endpoints {
		out[i] = s.endpoints[(start+i)%len(s.endpoints)]
	}
	return out
}

func (s *HanzodStore) advanceEndpoint() {
	s.mu.Lock()
	s.idx = (s.idx + 1) % len(s.endpoints)
	s.mu.Unlock()
}

type hanzodLeaseResp struct {
	OK     bool            `json:"ok"`
	Exists bool            `json:"exists"`
	ModRev int64           `json:"mod_rev"`
	Key    string          `json:"key"`
	Value  json.RawMessage `json:"value,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func (s *HanzodStore) doJSON(ctx context.Context, method, path string, payload any) (int, hanzodLeaseResp, error) {
	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return 0, hanzodLeaseResp{}, err
		}
	}
	tok, err := s.bearer()
	if err != nil {
		return 0, hanzodLeaseResp{}, err
	}
	var lastErr error
	for _, ep := range s.orderedEndpoints() {
		if ctx.Err() != nil {
			return 0, hanzodLeaseResp{}, ctx.Err()
		}
		rctx, cancel := context.WithTimeout(ctx, s.timeout)
		var body io.Reader
		if bodyBytes != nil {
			body = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(rctx, method, ep+path, body)
		if err != nil {
			cancel()
			return 0, hanzodLeaseResp{}, err
		}
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := s.client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			s.advanceEndpoint()
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHanzodLeaseRespBytes))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			s.advanceEndpoint()
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("hanzod %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
			s.advanceEndpoint()
			continue
		}
		var parsed hanzodLeaseResp
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &parsed)
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict {
			return resp.StatusCode, parsed, nil
		}
		return resp.StatusCode, parsed, fmt.Errorf("hanzod %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if lastErr == nil {
		lastErr = ErrQuasarQuorumLost
	}
	return 0, hanzodLeaseResp{}, fmt.Errorf("%w: %v", lease.ErrQuorumLost, lastErr)
}

func decodeHanzodLeaseRecord(resp hanzodLeaseResp) (lease.Record, error) {
	if !resp.Exists || len(resp.Value) == 0 || string(resp.Value) == "null" {
		return lease.Record{Exists: false, ModRev: resp.ModRev}, nil
	}
	var wl lease.WriterLease
	if err := json.Unmarshal(resp.Value, &wl); err != nil {
		return lease.Record{}, fmt.Errorf("hanzod lease decode: %w", err)
	}
	return lease.Record{Lease: wl, ModRev: resp.ModRev, Exists: true}, nil
}

func decodeHanzodStateRecord(resp hanzodLeaseResp) (QuasarStateRecord, error) {
	if !resp.Exists || len(resp.Value) == 0 || string(resp.Value) == "null" {
		return QuasarStateRecord{Exists: false, ModRev: resp.ModRev}, nil
	}
	var st QuasarMasterState
	if err := json.Unmarshal(resp.Value, &st); err != nil {
		return QuasarStateRecord{}, fmt.Errorf("hanzod state decode: %w", err)
	}
	return QuasarStateRecord{State: st, ModRev: resp.ModRev, Exists: true}, nil
}

// --- lease.Store ---

func (s *HanzodStore) doGet(ctx context.Context, key string) (int, hanzodLeaseResp, error) {
	if s.useZAP {
		return s.doZAP(ctx, s3ZapOpLeaseGet, s3ZapOpLeaseGetResp, s3EncodeLeaseGetReq(key))
	}
	return s.doJSON(ctx, http.MethodGet, "/v1/ha/leases?key="+url.QueryEscape(key), nil)
}

func (s *HanzodStore) doCreate(ctx context.Context, key string, value any) (int, hanzodLeaseResp, error) {
	if s.useZAP {
		raw, err := json.Marshal(value)
		if err != nil {
			return 0, hanzodLeaseResp{}, err
		}
		return s.doZAP(ctx, s3ZapOpLeaseCreate, s3ZapOpLeaseCreateResp, s3EncodeLeaseCreateReq(key, s.service, raw))
	}
	return s.doJSON(ctx, http.MethodPost, "/v1/ha/leases/create", map[string]any{
		"key":     key,
		"service": s.service,
		"value":   value,
	})
}

func (s *HanzodStore) doCAS(ctx context.Context, key string, expectedModRev int64, value any) (int, hanzodLeaseResp, error) {
	if s.useZAP {
		raw, err := json.Marshal(value)
		if err != nil {
			return 0, hanzodLeaseResp{}, err
		}
		return s.doZAP(ctx, s3ZapOpLeaseCAS, s3ZapOpLeaseCASResp, s3EncodeLeaseCASReq(key, expectedModRev, s.service, raw))
	}
	return s.doJSON(ctx, http.MethodPost, "/v1/ha/leases/cas", map[string]any{
		"key":              key,
		"service":          s.service,
		"expected_mod_rev": expectedModRev,
		"value":            value,
	})
}

func (s *HanzodStore) Get(ctx context.Context, key string) (lease.Record, error) {
	_, parsed, err := s.doGet(ctx, key)
	if err != nil {
		return lease.Record{}, err
	}
	return decodeHanzodLeaseRecord(parsed)
}

func (s *HanzodStore) Create(ctx context.Context, key string, next lease.WriterLease) (bool, lease.Record, error) {
	status, parsed, err := s.doCreate(ctx, key, next)
	if err != nil {
		return false, lease.Record{}, err
	}
	rec, derr := decodeHanzodLeaseRecord(parsed)
	if derr != nil {
		return false, lease.Record{}, derr
	}
	return status == http.StatusOK && parsed.OK, rec, nil
}

func (s *HanzodStore) CompareAndSwap(ctx context.Context, key string, expectedModRev int64, next lease.WriterLease) (bool, lease.Record, error) {
	status, parsed, err := s.doCAS(ctx, key, expectedModRev, next)
	if err != nil {
		return false, lease.Record{}, err
	}
	rec, derr := decodeHanzodLeaseRecord(parsed)
	if derr != nil {
		return false, lease.Record{}, derr
	}
	return status == http.StatusOK && parsed.OK, rec, nil
}

// --- QuasarStateStore ---

func (s *HanzodStore) Load(ctx context.Context, key string) (QuasarStateRecord, error) {
	_, parsed, err := s.doGet(ctx, key)
	if err != nil {
		return QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, err)
	}
	return decodeHanzodStateRecord(parsed)
}

func (s *HanzodStore) Commit(ctx context.Context, key string, expectedModRev int64, next QuasarMasterState) (bool, QuasarStateRecord, error) {
	if next.Epoch == 0 || next.Writer == "" {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: epoch and writer required", ErrQuasarStaleEpoch)
	}
	if s.auth != nil {
		if err := s.auth.VerifyLeaseCert(next.QuasarCert); err != nil {
			return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarStaleEpoch, err)
		}
	}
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

	var (
		status int
		parsed hanzodLeaseResp
	)
	if expectedModRev == 0 {
		status, parsed, err = s.doCreate(ctx, key, next)
	} else {
		status, parsed, err = s.doCAS(ctx, key, expectedModRev, next)
	}
	if err != nil {
		return false, QuasarStateRecord{}, fmt.Errorf("%w: %v", ErrQuasarQuorumLost, err)
	}
	rec, derr := decodeHanzodStateRecord(parsed)
	if derr != nil {
		return false, QuasarStateRecord{}, derr
	}
	if status == http.StatusOK && parsed.OK {
		_ = s.fence.Admit(ha.Lease{
			Key:   key,
			Owner: ha.Member{ID: next.Writer, Addr: next.Writer},
			Round: ha.Round(next.Epoch),
		})
		return true, rec, nil
	}
	return false, rec, nil
}

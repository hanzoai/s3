package s3server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ha/kine"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/sequence"
	"hanzo.ai/s3/s3/topology"
)

type fakeS3Hanzod struct {
	mu      sync.Mutex
	rev     int64
	records map[string]struct {
		modRev int64
		val    json.RawMessage
	}
	wantToken string
	down      bool
	services  []string
}

func newFakeS3Hanzod(t *testing.T, wantToken string) (*fakeS3Hanzod, *httptest.Server, *tls.Config) {
	t.Helper()
	pki := mintServerTestMLDSA65PKI(t, "hanzod.hanzo.test")
	f := &fakeS3Hanzod{
		records: make(map[string]struct {
			modRev int64
			val    json.RawMessage
		}),
		wantToken: wantToken,
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(f.handle))
	srv.TLS = &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		Certificates:           []tls.Certificate{pki.serverCert},
		ClientCAs:              pki.caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
	}
	srv.StartTLS()
	cliTLS := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		Certificates:           []tls.Certificate{pki.clientCert},
		RootCAs:                pki.caPool,
		ServerName:             "127.0.0.1",
		SessionTicketsDisabled: true,
	}
	return f, srv, cliTLS
}

func (f *fakeS3Hanzod) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "quorum lost", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodPost && f.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+f.wantToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/ha/leases":
		key := r.URL.Query().Get("key")
		rec, ok := f.records[key]
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"exists": false, "mod_rev": 0, "key": key})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"exists": true, "mod_rev": rec.modRev, "key": key, "value": rec.val})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/ha/leases/create":
		var body struct {
			Key     string          `json:"key"`
			Service string          `json:"service"`
			Value   json.RawMessage `json:"value"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if cur, ok := f.records[body.Key]; ok {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "exists": true, "mod_rev": cur.modRev, "key": body.Key, "value": cur.val})
			return
		}
		f.rev++
		f.services = append(f.services, body.Service)
		f.records[body.Key] = struct {
			modRev int64
			val    json.RawMessage
		}{modRev: f.rev, val: body.Value}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": true, "mod_rev": f.rev, "key": body.Key, "value": body.Value})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/ha/leases/cas":
		var body struct {
			Key            string          `json:"key"`
			Service        string          `json:"service"`
			ExpectedModRev int64           `json:"expected_mod_rev"`
			Value          json.RawMessage `json:"value"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		cur, ok := f.records[body.Key]
		if !ok || cur.modRev != body.ExpectedModRev {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "exists": ok, "mod_rev": cur.modRev, "key": body.Key, "value": cur.val})
			return
		}
		f.rev++
		f.records[body.Key] = struct {
			modRev int64
			val    json.RawMessage
		}{modRev: f.rev, val: body.Value}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "exists": true, "mod_rev": f.rev, "key": body.Key, "value": body.Value})
	default:
		http.NotFound(w, r)
	}
}

func TestS3HanzodStoreQuasarCoordinatorFailoverAndWriterProbe(t *testing.T) {
	tokFile := filepath.Join(t.TempDir(), "ha.token")
	if err := os.WriteFile(tokFile, []byte("s3-ha-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake, srv, cliTLS := newFakeS3Hanzod(t, "s3-ha-tok")
	defer srv.Close()

	// Unconfigured TLS must fail closed unconditionally.
	if _, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:            topology.NewTopology("topo", sequence.NewMemorySequencer(), 30000, 5, false),
		Self:            pb.ServerAddress("s3-0:9333.19333"),
		HanzodEndpoints: []string{srv.URL},
		HanzodTokenFile: tokFile,
	}); !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("NewQuasarCoordinator without KineTLSConfig = %v, want kine.ErrPQConfigRequired", err)
	}

	now := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	m0 := pb.ServerAddress("s3-0:9333.19333")
	m1 := pb.ServerAddress("s3-1:9333.19333")
	peers := []pb.ServerAddress{m0, m1}

	topo0 := topology.NewTopology("topo", sequence.NewMemorySequencer(), 30000, 5, false)
	topo1 := topology.NewTopology("topo", sequence.NewMemorySequencer(), 30000, 5, false)

	qc0, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:            topo0,
		Self:            m0,
		Peers:           peers,
		HanzodEndpoints: []string{srv.URL},
		HanzodTokenFile: tokFile,
		KineTLSConfig:   cliTLS,
		LeaseTTL:        10 * time.Second,
		RenewInterval:   3 * time.Second,
		Now:             nowFn,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator(m0): %v", err)
	}
	defer qc0.Stop()
	topo0.Coordinator = qc0

	qc1, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:            topo1,
		Self:            m1,
		Peers:           peers,
		HanzodEndpoints: []string{srv.URL},
		HanzodTokenFile: tokFile,
		KineTLSConfig:   cliTLS,
		LeaseTTL:        10 * time.Second,
		RenewInterval:   3 * time.Second,
		Now:             nowFn,
	})
	if err != nil {
		t.Fatalf("NewQuasarCoordinator(m1): %v", err)
	}
	defer qc1.Stop()
	topo1.Coordinator = qc1

	ctx := context.Background()
	if _, err := qc0.Reconcile(ctx); err != nil {
		t.Fatalf("qc0 reconcile: %v", err)
	}
	if !qc0.IsWriter() || qc0.FencingEpoch() != 1 {
		t.Fatalf("expected qc0 writer at epoch 1, got isWriter=%v epoch=%d", qc0.IsWriter(), qc0.FencingEpoch())
	}
	fake.mu.Lock()
	if len(fake.services) == 0 || fake.services[0] != "s3" {
		t.Fatalf("expected create service=s3, got %v", fake.services)
	}
	fake.mu.Unlock()
	if _, err := qc1.Reconcile(ctx); err != nil {
		t.Fatalf("qc1 reconcile: %v", err)
	}
	if qc1.IsWriter() {
		t.Fatal("expected qc1 to be standby while qc0 holds lease")
	}

	// Verify /cluster/writer returns 200 on writer and 503 on standby.
	ms0 := &MasterServer{Topo: topo0}
	ms1 := &MasterServer{Topo: topo1}
	rec0 := httptest.NewRecorder()
	ms0.ClusterWriterHandler(rec0, httptest.NewRequest(http.MethodGet, "/cluster/writer", nil))
	if rec0.Code != http.StatusOK {
		t.Fatalf("writer /cluster/writer status = %d, want 200", rec0.Code)
	}
	rec1 := httptest.NewRecorder()
	ms1.ClusterWriterHandler(rec1, httptest.NewRequest(http.MethodGet, "/cluster/writer", nil))
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby /cluster/writer status = %d, want 503", rec1.Code)
	}

	// Allocate volume ID on m0 and verify persisted state survives failover to m1.
	vid, _, err := qc0.AllocateVolumeId(1)
	if err != nil || vid != 1 {
		t.Fatalf("AllocateVolumeId on m0: vid=%d err=%v", vid, err)
	}

	advance(12 * time.Second)
	if _, err := qc1.Reconcile(ctx); err != nil {
		t.Fatalf("qc1 takeover: %v", err)
	}
	if !qc1.IsWriter() || qc1.FencingEpoch() != 2 {
		t.Fatalf("expected qc1 takeover at epoch 2, got isWriter=%v epoch=%d", qc1.IsWriter(), qc1.FencingEpoch())
	}
	vid2, _, err := qc1.AllocateVolumeId(1)
	if err != nil || vid2 != 2 {
		t.Fatalf("AllocateVolumeId on m1 after failover: vid=%d err=%v, want 2", vid2, err)
	}

	// Quorum loss fails closed.
	fake.mu.Lock()
	fake.down = true
	fake.mu.Unlock()
	if _, err := qc1.Reconcile(ctx); err == nil {
		t.Fatal("expected quorum loss error on qc1")
	}
	if !qc1.IsWriter() {
		t.Fatal("a lease that stands must outlive a question without an answer")
	}
	advance(12 * time.Second)
	if _, err := qc1.Reconcile(ctx); err == nil || qc1.IsWriter() {
		t.Fatalf("writer=%t err=%v: a writer stops when its lease runs out", qc1.IsWriter(), err)
	}
}

package s3api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

func TestReadyzHandlerStatesAndRace(t *testing.T) {
	var failUpstream sync.Mutex
	var upstreamErr error

	s3a := &S3ApiServer{
		option:    &S3ApiServerOption{},
		readyzTTL: 1 * time.Millisecond,
		readyCheck: func(ctx context.Context) error {
			failUpstream.Lock()
			defer failUpstream.Unlock()
			return upstreamErr
		},
	}

	router := mux.NewRouter()
	s3a.registerRouter(router)

	call := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}

	// 1. Healthy: /readyz, /healthz, /status all return 200 OK.
	for _, path := range []string{"/readyz", "/healthz", "/status"} {
		w := call(http.MethodGet, path)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s when healthy = %d, want 200 (body=%q)", path, w.Code, w.Body.String())
		}
	}
	if w := call(http.MethodHead, "/readyz"); w.Code != http.StatusOK {
		t.Fatalf("HEAD /readyz when healthy = %d, want 200", w.Code)
	}

	// 2. Upstream filer/master check failure: /readyz returns 503; /healthz stays 200.
	failUpstream.Lock()
	upstreamErr = errors.New("filer quorum unreachable")
	failUpstream.Unlock()
	time.Sleep(5 * time.Millisecond) // expire short test TTL

	rw := call(http.MethodGet, "/readyz")
	if rw.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz with upstream error = %d, want 503", rw.Code)
	}
	var errBody map[string]any
	if err := json.Unmarshal(rw.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode 503 body: %v", err)
	}
	if ready, _ := errBody["ready"].(bool); ready {
		t.Fatalf("expected ready=false on upstream failure, got %+v", errBody)
	}
	if w := call(http.MethodGet, "/healthz"); w.Code != http.StatusOK {
		t.Fatalf("GET /healthz with upstream error = %d, want 200 (backwards compatible)", w.Code)
	}

	// Clear upstream error -> recovers back to 200 after TTL expiry.
	failUpstream.Lock()
	upstreamErr = nil
	failUpstream.Unlock()
	time.Sleep(5 * time.Millisecond)
	if w := call(http.MethodGet, "/readyz"); w.Code != http.StatusOK {
		t.Fatalf("GET /readyz after recovery = %d, want 200", w.Code)
	}

	// 3. Concurrent reads while flipping draining (verifies -race safety and immediate cache invalidation):
	//    /readyz must immediately return 503 with draining=true while /healthz & /status stay 200.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				w := call(http.MethodGet, "/readyz")
				if w.Code != http.StatusOK && w.Code != http.StatusServiceUnavailable {
					t.Errorf("unexpected status during drain flip: %d", w.Code)
				}
			}
		}()
	}
	s3a.SetDraining()
	wg.Wait()

	dw := call(http.MethodGet, "/readyz")
	if dw.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz while draining = %d, want 503", dw.Code)
	}
	var drainBody map[string]any
	if err := json.Unmarshal(dw.Body.Bytes(), &drainBody); err != nil {
		t.Fatalf("decode draining body: %v", err)
	}
	if draining, _ := drainBody["draining"].(bool); !draining {
		t.Fatalf("expected draining=true, got %+v", drainBody)
	}
	for _, path := range []string{"/healthz", "/status"} {
		if w := call(http.MethodGet, path); w.Code != http.StatusOK {
			t.Fatalf("GET %s while draining = %d, want 200", path, w.Code)
		}
	}
}

func TestReadyzSingleFlightCoalescingAndTTL(t *testing.T) {
	var calls atomic.Int32
	gate := make(chan struct{})
	firstEntered := make(chan struct{})

	s3a := &S3ApiServer{
		option:    &S3ApiServerOption{},
		readyzTTL: 500 * time.Millisecond,
		readyCheck: func(ctx context.Context) error {
			if calls.Add(1) == 1 {
				close(firstEntered)
			}
			<-gate
			return nil
		},
	}

	router := mux.NewRouter()
	s3a.registerRouter(router)

	// Burst of 16 concurrent /readyz probes must coalesce into exactly ONE upstream call.
	const burst = 16
	var wg sync.WaitGroup
	codes := make([]int, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			codes[idx] = w.Code
		}(i)
	}

	<-firstEntered
	time.Sleep(25 * time.Millisecond) // let remaining burst goroutines coalesce onto inflight
	close(gate)
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("burst caller %d got %d, want 200", i, code)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream probe calls during burst = %d, want 1 (single-flight)", got)
	}

	// Follow-up probe within 500ms TTL must hit the cache (still 1 total upstream call).
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("cached /readyz = %d, want 200", w.Code)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream probe calls within TTL = %d, want 1", got)
	}

	// SetDraining must immediately invalidate cached 200 and return 503.
	s3a.SetDraining()
	dw := httptest.NewRecorder()
	router.ServeHTTP(dw, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if dw.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz after SetDraining with warm cache = %d, want 503", dw.Code)
	}
}

func TestReadyzStrictTimeoutBoundOnBlackholedFiler(t *testing.T) {
	var calls atomic.Int32
	unblock := make(chan struct{})
	defer close(unblock)

	s3a := &S3ApiServer{
		option:        &S3ApiServerOption{},
		readyzTimeout: 50 * time.Millisecond,
		readyzTTL:     500 * time.Millisecond,
		readyCheck: func(ctx context.Context) error {
			calls.Add(1)
			// Simulate a blackholed TCP dial that ignores ctx cancellation.
			<-unblock
			return nil
		},
	}

	router := mux.NewRouter()
	s3a.registerRouter(router)

	// Burst of 8 probes against a blackholed filer must ALL return 503 within bounded time
	// while spawning at most ONE single-flight probe goroutine.
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("GET /readyz on blackholed filer = %d, want 503", w.Code)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("/readyz on blackholed filer took %v, want bounded near 50ms", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("blackholed filer probe count = %d, want 1 (bounded single-flight)", got)
	}
}

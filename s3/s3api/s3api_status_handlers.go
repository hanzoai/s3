package s3api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3err"
)

const (
	readyzCheckTimeout = 2 * time.Second
	readyzCacheTTL     = 500 * time.Millisecond
)

type readyzCall struct {
	done chan struct{}
	err  error
}

type readyzCache struct {
	mu        sync.Mutex
	inflight  *readyzCall
	hasResult bool
	lastErr   error
	expiresAt time.Time
}

func (c *readyzCache) invalidate() {
	c.mu.Lock()
	c.hasResult = false
	c.mu.Unlock()
}

func (s3a *S3ApiServer) StatusHandler(w http.ResponseWriter, r *http.Request) {
	// write out the response code and content type header
	s3err.WriteResponse(w, r, http.StatusOK, []byte{}, "")
}

// ReadyzHandler reports whether this S3 gateway is ready to serve traffic on
// both the HTTP (:9000) and Pure-PQ ZAP (:18902) listeners. It returns 503
// immediately once draining begins on SIGTERM/SIGINT or whenever upstream
// filer/master connectivity fails. Concurrent probes coalesce via single-flight
// with a short TTL cache and are strictly bounded by readyzCheckTimeout so a
// blackholed filer cannot stall /readyz or spawn unbounded goroutines.
func (s3a *S3ApiServer) ReadyzHandler(w http.ResponseWriter, r *http.Request) {
	if s3a.IsDraining() {
		body, _ := json.Marshal(map[string]any{"ready": false, "draining": true})
		s3err.WriteResponse(w, r, http.StatusServiceUnavailable, body, "application/json")
		return
	}
	err := s3a.checkReadiness(r.Context())
	if s3a.IsDraining() {
		body, _ := json.Marshal(map[string]any{"ready": false, "draining": true})
		s3err.WriteResponse(w, r, http.StatusServiceUnavailable, body, "application/json")
		return
	}
	if err != nil {
		body, _ := json.Marshal(map[string]any{"ready": false, "error": err.Error()})
		s3err.WriteResponse(w, r, http.StatusServiceUnavailable, body, "application/json")
		return
	}
	body, _ := json.Marshal(map[string]any{"ready": true})
	s3err.WriteResponse(w, r, http.StatusOK, body, "application/json")
}

func (s3a *S3ApiServer) effectiveReadyzTimeout() time.Duration {
	if s3a.readyzTimeout > 0 {
		return s3a.readyzTimeout
	}
	return readyzCheckTimeout
}

func (s3a *S3ApiServer) effectiveReadyzTTL() time.Duration {
	if s3a.readyzTTL > 0 {
		return s3a.readyzTTL
	}
	return readyzCacheTTL
}

func (s3a *S3ApiServer) checkReadiness(ctx context.Context) error {
	timeout := s3a.effectiveReadyzTimeout()
	ttl := s3a.effectiveReadyzTTL()

	s3a.readyz.mu.Lock()
	if s3a.readyz.hasResult && time.Now().Before(s3a.readyz.expiresAt) {
		err := s3a.readyz.lastErr
		s3a.readyz.mu.Unlock()
		return err
	}
	call := s3a.readyz.inflight
	if call == nil {
		call = &readyzCall{done: make(chan struct{})}
		s3a.readyz.inflight = call
		s3a.readyz.mu.Unlock()

		// Bounded single-flight probe: at most one upstream check runs at a time even
		// if a blackholed filer dial ignores context cancellation.
		go func() {
			probeCtx, cancel := context.WithTimeout(context.Background(), timeout)
			err := s3a.runReadinessProbe(probeCtx)
			cancel()

			call.err = err
			s3a.readyz.mu.Lock()
			s3a.readyz.inflight = nil
			if !s3a.IsDraining() {
				s3a.readyz.hasResult = true
				s3a.readyz.lastErr = err
				s3a.readyz.expiresAt = time.Now().Add(ttl)
			}
			s3a.readyz.mu.Unlock()
			close(call.done)
		}()
	} else {
		s3a.readyz.mu.Unlock()
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, timeout)
	defer waitCancel()
	select {
	case <-call.done:
		return call.err
	case <-waitCtx.Done():
		return waitCtx.Err()
	}
}

func (s3a *S3ApiServer) runReadinessProbe(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s3a.readyCheck != nil {
		return s3a.readyCheck(ctx)
	}
	if s3a.filerClient == nil && (s3a.option == nil || len(s3a.option.Filers) == 0) {
		return nil
	}
	return s3a.WithFilerClient(false, func(client filer_pb.HanzoFilerClient) error {
		_, err := client.GetFilerConfiguration(ctx, &filer_pb.GetFilerConfigurationRequest{})
		return err
	})
}

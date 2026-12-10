package operation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/s3/s3/security"
)

func TestUploadRetryStopsWhenSameVolumeDegraded(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "replica breaker open: volume 1695 replica 10.0.0.235:8080 temporarily unavailable",
		})
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}

	uploader := newUploader(srv.Client())
	opt := &UploadOption{
		Filename:    "chunk.bin",
		MaxAttempts: 1,
	}
	assignCount := 0
	_, _, uploadErr := uploader.uploadWithRetryData(
		func() (string, string, security.EncodedJwt, error) {
			assignCount++
			return "1695,0102030405", u.Host, "", nil
		},
		opt,
		func(host, fileId string) string {
			return "http://" + host + "/" + fileId
		},
		[]byte("payload"),
	)
	if uploadErr == nil {
		t.Fatal("expected upload error when replica breaker is open")
	}
	if !strings.Contains(uploadErr.Error(), "still unavailable") && !strings.Contains(uploadErr.Error(), "replica breaker open") {
		t.Fatalf("unexpected upload error: %v", uploadErr)
	}
	// First attempt tries upload and fails with "replica breaker open" on vol 1695;
	// second assign returns the same vol 1695 and fails fast BEFORE issuing a 2nd HTTP POST.
	if assignCount != 2 {
		t.Fatalf("expected 2 assigns before aborting degraded volume loop, got %d", assignCount)
	}
	if gotHits := hits.Load(); gotHits != 1 {
		t.Fatalf("expected 1 HTTP upload attempt (second aborted pre-POST), got %d", gotHits)
	}
}

// TestUploadDataFastFailsOnStoragePressureWithoutRetries verifies that even with
// default MaxAttempts (3), retriedUploadData does NOT retry the same URL when
// the volume server signals read-only / storage pressure / breaker open / unmet durability.
func TestUploadDataFastFailsOnStoragePressureWithoutRetries(t *testing.T) {
	for _, errMsg := range []string{
		"failed to write to local disk: volume 1695 is read only",
		"replica breaker open: volume 1695 replica 10.0.0.235:8080 temporarily unavailable",
		"write /data: no space left on device",
		"durability threshold not met for volume 1695: have 0 remote replicas + 1 local, require 2 copies",
	} {
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": errMsg})
		}))
		uploader := newUploader(srv.Client())
		start := time.Now()
		_, err := uploader.UploadData(context.Background(), []byte("payload"), &UploadOption{
			UploadUrl: srv.URL + "/1695,0102030405",
			Filename:  "chunk.bin",
			// Default MaxAttempts (0 -> 3): must STILL issue only 1 POST!
		})
		elapsed := time.Since(start)
		srv.Close()

		if err == nil {
			t.Fatalf("expected error for %q, got nil", errMsg)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("retry amplification for %q: expected 1 HTTP attempt, got %d", errMsg, got)
		}
		if elapsed > time.Second {
			t.Fatalf("storage-pressure error %q did not fast-fail: took %v", errMsg, elapsed)
		}
	}
}

// TestUploadRetryCtxBoundsMultiVolumePressureAndCancels verifies that alternating
// degraded volumes (A -> B -> A) fail fast after maxDegradedVolumeRetries and
// cancelled contexts abort immediately without sleeping.
func TestUploadRetryCtxBoundsMultiVolumePressureAndCancels(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "failed to write to local disk: volume is read only",
		})
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	uploader := newUploader(srv.Client())

	// Alternating volumes 100 -> 101 -> 100 must cap at 2 distinct degraded volumes.
	assigns := 0
	vids := []string{"100,1", "101,2", "100,3", "102,4"}
	_, _, uploadErr := uploader.uploadWithRetryDataCtx(
		context.Background(),
		func() (string, string, security.EncodedJwt, error) {
			fid := vids[assigns%len(vids)]
			assigns++
			return fid, u.Host, "", nil
		},
		&UploadOption{Filename: "chunk.bin"},
		func(host, fileId string) string { return "http://" + host + "/" + fileId },
		[]byte("payload"),
	)
	if uploadErr == nil {
		t.Fatal("expected error under multi-volume storage pressure")
	}
	if assigns != maxDegradedVolumeRetries {
		t.Fatalf("expected %d assigns before fast-failing cluster storage pressure, got %d", maxDegradedVolumeRetries, assigns)
	}
	if got := hits.Load(); got != maxDegradedVolumeRetries {
		t.Fatalf("expected %d HTTP hits (1 per distinct degraded volume, no inner amplification), got %d", maxDegradedVolumeRetries, got)
	}

	// Context cancellation aborts immediately before issuing any assign/upload.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	hits.Store(0)
	assigns = 0
	_, _, cancelErr := uploader.uploadWithRetryDataCtx(
		cancelCtx,
		func() (string, string, security.EncodedJwt, error) {
			assigns++
			return "200,1", u.Host, "", nil
		},
		&UploadOption{Filename: "chunk.bin"},
		func(host, fileId string) string { return "http://" + host + "/" + fileId },
		[]byte("payload"),
	)
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", cancelErr)
	}
	if assigns != 0 || hits.Load() != 0 {
		t.Fatalf("expected 0 assigns/uploads on cancelled ctx, got assigns=%d hits=%d", assigns, hits.Load())
	}
}

type failingResetHTTPClient struct {
	calls atomic.Int64
}

func (c *failingResetHTTPClient) Do(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, errors.New("read tcp: connection reset by peer")
}

// TestUploadContentNoHiddenInnerRetryWhenMaxAttemptsOne proves that setting
// MaxAttempts=1 (used by replication fail-fast) issues strictly 1 HTTP call
// even on connection reset by peer.
func TestUploadContentNoHiddenInnerRetryWhenMaxAttemptsOne(t *testing.T) {
	client := &failingResetHTTPClient{}
	uploader := newUploader(client)
	_, err := uploader.UploadData(context.Background(), []byte("payload"), &UploadOption{
		UploadUrl:   "http://127.0.0.1:18080/1,1",
		Filename:    "chunk.bin",
		MaxAttempts: 1,
	})
	if err == nil {
		t.Fatal("expected error from reset client")
	}
	if got := client.calls.Load(); got != 1 {
		t.Fatalf("expected strictly 1 HTTP attempt when MaxAttempts=1, got %d", got)
	}
}

func TestIsStoragePressureOrBreakerErrClassification(t *testing.T) {
	for _, msg := range []string{
		"failed to write to local disk: volume 1695 is read only",
		"replica breaker open: volume 1695 replica 10.0.0.235:8080 temporarily unavailable",
		"write /data: no space left on device",
		"durability threshold not met for volume 42",
		"insufficient writable replicas for volume 42",
		"read-only file system",
	} {
		if !isStoragePressureOrBreakerErr(errString(msg)) {
			t.Fatalf("expected true for %q", msg)
		}
	}
	if isStoragePressureOrBreakerErr(errString("checksum mismatch")) {
		t.Fatal("expected false for unrelated error")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

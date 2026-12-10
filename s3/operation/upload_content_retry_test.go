package operation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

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

func TestIsStoragePressureOrBreakerErrClassification(t *testing.T) {
	for _, msg := range []string{
		"failed to write to local disk: volume 1695 is read only",
		"replica breaker open: volume 1695 replica 10.0.0.235:8080 temporarily unavailable",
		"write /data: no space left on device",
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

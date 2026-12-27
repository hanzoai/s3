package s3api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	util_http "hanzo.ai/s3/s3/util/http"
)

func TestDoVolumeServerHTTPRequest(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("chunk-ok"))
	}))
	defer ts.Close()

	// Exercise request path before and after InitGlobalHttpClient.
	for _, initGlobal := range []bool{false, true} {
		if initGlobal {
			util_http.InitGlobalHttpClient()
		}
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/3,0123", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := doVolumeServerHTTPRequest(req)
		if err != nil {
			t.Fatalf("doVolumeServerHTTPRequest(initGlobal=%v): %v", initGlobal, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "chunk-ok" {
			t.Fatalf("initGlobal=%v: got %d %q, want 200 chunk-ok", initGlobal, resp.StatusCode, string(body))
		}
	}
}

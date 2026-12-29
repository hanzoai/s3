package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hanzo.ai/s3/s3/util"
)

func TestReplicaReadPrivacy(t *testing.T) {
	InitGlobalHttpClient()
	const sensitive = "private-fixture"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, sensitive, http.StatusNotFound)
	}))
	defer server.Close()
	for _, key := range [][]byte{nil, util.GenCipherKey()} {
		retry, err := ReadUrlAsStream(context.Background(), server.URL+"/"+sensitive+"?key="+sensitive, "", key, false, true, 0, 3, func([]byte) { t.Error("error body delivered") })
		if !retry || err == nil || strings.Contains(err.Error(), sensitive) || strings.Contains(err.Error(), server.URL) {
			t.Fatalf("unsafe error: %v", err)
		}
		if key == nil && !errors.Is(err, ErrNotFound) {
			t.Fatal("lost not found")
		}
		if strings.Contains(err.Error(), "404 Not Found: not found") != (key == nil) {
			t.Fatal("text-only backup sinks lost the distinction between a missing object and a routing miss")
		}
		if key != nil && ChunkReadReason(err) != "HTTP 404" {
			t.Fatal("missing encrypted retry reason")
		}
	}
	_, err := chunkStatusError(&http.Response{StatusCode: 503, Status: "503 " + sensitive})
	if ChunkReadReason(err) != "HTTP 503" || strings.Contains(err.Error(), sensitive) {
		t.Fatal("reflected status text")
	}
	for _, cause := range []error{context.Canceled, io.ErrUnexpectedEOF, ErrTooManyRequests, errors.New(sensitive)} {
		safe := SafeChunkError(fmt.Errorf("%s: %w", sensitive, cause))
		if !errors.Is(safe, cause) || strings.Contains(safe.Error(), sensitive) || strings.Contains(ChunkReadReason(safe), sensitive) {
			t.Fatal("lost cause or leaked detail")
		}
	}
}

func TestFlattenedChunkReadErrors(t *testing.T) {
	const marker = "404 Not Found: not found"
	for _, cause := range []error{ErrNoChunkLocations, chunkHTTPStatus(http.StatusNotFound), chunkHTTPStatus(http.StatusForbidden), ErrTooManyRequests, io.ErrUnexpectedEOF, errors.New(marker)} {
		if strings.Contains(SafeChunkError(cause).Error(), marker) {
			t.Fatal("an unconfirmed failure acquired a missing-object marker")
		}
	}
	err := SafeChunkError(fmt.Errorf("private-fixture: %w", ErrNotFound))
	if !strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "private-fixture") || !errors.Is(err, ErrNotFound) {
		t.Fatal("missing object must keep a fixed marker and the wrapped cause")
	}
}

func TestReplicaReadExactBoundary(t *testing.T) {
	InitGlobalHttpClient()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/deny" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "abc")
		w.(http.Flusher).Flush() // EOF or the next chunk arrives in a separate read.
		if r.URL.Path == "/extra" {
			_, _ = io.WriteString(w, "d")
		}
	}))
	defer server.Close()
	ctx := context.Background()
	b := make([]byte, 3)
	n, retry, err := readUrlDirectToBuffer(ctx, server.URL+"/exact", "", b)
	if n != 3 || retry || err != nil || string(b) != "abc" {
		t.Fatalf("exact n=%d retry=%t err=%v", n, retry, err)
	}
	_, retry, err = readUrlDirectToBuffer(ctx, server.URL+"/extra", "", b)
	if !retry || !errors.Is(err, errChunkTooLong) {
		t.Fatalf("extra retry=%t err=%v", retry, err)
	}
	for _, full := range []bool{true, false} {
		n, err := RetriedFetchChunkData(ctx, b, []string{server.URL + "/extra", server.URL + "/deny"}, nil, false, full, 0, "synthetic")
		if n != 0 || err == nil || !bytes.Equal(b, make([]byte, 3)) {
			t.Fatalf("invalid prefix retained n=%d err=%v", n, err)
		}
	}
}

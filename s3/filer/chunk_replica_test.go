package filer

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/util"
	util_http "hanzo.ai/s3/s3/util/http"
)

func syntheticReplica(t *testing.T, status int, body []byte, gzipBody bool) (string, *atomic.Int32) {
	t.Helper()
	hits := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if gzipBody {
			w.Header().Set("Content-Encoding", "gzip")
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server.URL, hits
}

func encodeReplica(t *testing.T, data string, key []byte, compressed bool) []byte {
	t.Helper()
	body := []byte(data)
	if compressed {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		body = buf.Bytes()
	}
	if key != nil {
		var err error
		body, err = util.Encrypt(body, key)
		if err != nil {
			t.Fatal(err)
		}
	}
	return body
}

func TestReplicaEncryptedMiss(t *testing.T) {
	key := util.GenCipherKey()
	miss, hits := syntheticReplica(t, 404, nil, false)
	good, reads := syntheticReplica(t, 200, encodeReplica(t, "abcdef", key, true), false)
	urls := []string{miss, good}
	if _, retry, err := util_http.GetAuthenticated(miss, ""); err == nil || retry {
		t.Fatal("generic 404 became retryable")
	}
	for _, test := range []struct {
		full   bool
		offset int64
		want   string
	}{{true, 0, "abcdef"}, {false, 2, "cde"}} {
		b := make([]byte, len(test.want))
		n, err := util_http.RetriedFetchChunkData(context.Background(), b, urls, key, true, test.full, test.offset, "synthetic")
		if err != nil || n != len(b) || string(b) != test.want {
			t.Fatalf("buffered n=%d err=%v", n, err)
		}
		var out bytes.Buffer
		n64, err := retriedStreamFetchChunkData(context.Background(), &out, urls, "", key, true, test.full, test.offset, len(b))
		if err != nil || n64 != int64(len(b)) || out.String() != test.want {
			t.Fatalf("stream n=%d err=%v", n64, err)
		}
	}
	var manifest bytes.Buffer
	_, err := retriedStreamFetchChunkData(context.Background(), &manifest, urls, "", key, true, true, 0, 0)
	if err != nil || manifest.String() != "abcdef" || hits.Load() != 6 || reads.Load() != 5 {
		t.Fatalf("manifest err=%v hits=%d/%d", err, hits.Load(), reads.Load())
	}
}

func TestReplicaRejectsPartialCacheEntry(t *testing.T) {
	key := util.GenCipherKey()
	for _, tc := range []struct {
		name string
		key  []byte
		gzip bool
	}{
		{"plain", nil, false}, {"gzip", nil, true}, {"encrypted", key, false}, {"encrypted-gzip", key, true},
	} {
		for _, body := range []string{"ab", "abcd"} {
			t.Run(tc.name+"/"+body, func(t *testing.T) {
				wireGzip := tc.gzip && tc.key == nil
				bad, badHits := syntheticReplica(t, 200, encodeReplica(t, body, tc.key, tc.gzip), wireGzip)
				terminal, terminalHits := syntheticReplica(t, 403, nil, false)
				good, goodHits := syntheticReplica(t, 200, encodeReplica(t, "xyz", tc.key, tc.gzip), wireGzip)
				var attempt atomic.Int32
				cache := newMockChunkCacheForReaderCache()
				rc := NewReaderCache(2, cache, func(context.Context, string) ([]string, error) {
					if attempt.Add(1) == 1 {
						return []string{bad, terminal, good}, nil
					}
					return []string{bad, good}, nil
				})
				defer rc.destroy()
				b := []byte("---")
				read := func() (int, error) {
					return rc.ReadChunkAt(context.Background(), b, "synthetic", tc.key, tc.gzip, 0, len(b), true)
				}
				if n, err := read(); err == nil || n != 0 || string(b) != "---" || cache.IsInCache("synthetic", true) || goodHits.Load() != 0 || terminalHits.Load() != 1 {
					t.Fatalf("invalid response accepted or forbidden retried n=%d err=%v", n, err)
				}
				if n, err := read(); err != nil || n != 3 || string(b) != "xyz" || badHits.Load() != 2 || goodHits.Load() != 1 || !cache.IsInCache("synthetic", true) {
					t.Fatalf("cache failed to recover n=%d err=%v", n, err)
				}
			})
		}
	}
}

func TestReplicaNoSplice(t *testing.T) {
	short, _ := syntheticReplica(t, 200, encodeReplica(t, "ab", nil, true), true)
	good, hits := syntheticReplica(t, 200, []byte("xyz"), false)
	var out bytes.Buffer
	n, err := retriedStreamFetchChunkData(context.Background(), &out, []string{short, good}, "", nil, true, true, 0, 3)
	if !errors.Is(err, io.ErrUnexpectedEOF) || n != 2 || out.String() != "ab" || hits.Load() != 0 {
		t.Fatalf("mixed stream n=%d err=%v hits=%d", n, err, hits.Load())
	}
}

func TestReplicaTerminalFailures(t *testing.T) {
	key := util.GenCipherKey()
	good, hits := syntheticReplica(t, 200, encodeReplica(t, "abc", key, false), false)
	for _, status := range []int{401, 403, 429, 200} {
		// A malformed error page must not turn denial into a retry. A 200
		// carrying ciphertext authenticated with another key is terminal too.
		deny, _ := syntheticReplica(t, status, encodeReplica(t, "abc", util.GenCipherKey(), false), status != 200)
		for _, ahead := range []int{1, 2} {
			client := &testMasterClient{urls: map[string][]string{"1,1": {deny, good}}}
			chunks := []*filer_pb.FileChunk{{FileId: "1,1", Size: 3, CipherKey: key}}
			stream, err := PrepareStreamContentWithPrefetch(context.Background(), client, noopJwt, chunks, 0, 3, 0, ahead)
			if err != nil {
				t.Fatal(err)
			}
			var data bytes.Buffer
			if err := stream(&data); err == nil || data.Len() != 0 || atomic.LoadInt32(&client.invalidatedCount) != 0 || hits.Load() != 0 {
				t.Fatalf("terminal response retried status=%d ahead=%d err=%v", status, ahead, err)
			}
		}
	}
}

func TestReplicaMissingLocationsAndEncryptedErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := util_http.RetriedFetchChunkData(ctx, make([]byte, 3), nil, nil, false, true, 0, "synthetic"); !errors.Is(err, util_http.ErrNoChunkLocations) || isChunkNotFoundError(err) {
		t.Fatalf("missing routes: %v", err)
	}
	key := util.GenCipherKey()
	miss, _ := syntheticReplica(t, 404, nil, false)
	invalid, _ := syntheticReplica(t, 200, encodeReplica(t, "abc", key, false), false)
	for _, location := range []string{miss, invalid} {
		var buf bytes.Buffer
		n, err := retriedStreamFetchChunkData(ctx, &buf, []string{location}, "", key, true, true, 0, 3)
		if err == nil || n != 0 || buf.Len() != 0 || isChunkNotFoundError(err) {
			t.Fatalf("failed encrypted chunk n=%d err=%v", n, err)
		}
	}
}

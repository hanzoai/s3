package repl_util

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"hanzo.ai/s3/s3/filer"
	util_http "hanzo.ai/s3/s3/util/http"
)

func TestCopyReplicaChunk(t *testing.T) {
	if util_http.GetGlobalHttpClient() == nil {
		util_http.InitGlobalHttpClient()
	}
	var secondary atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			w.WriteHeader(404)
		case "/forbidden":
			w.WriteHeader(403)
		case "/short":
			_, _ = w.Write([]byte("ab"))
		case "/primary":
			_, _ = w.Write([]byte("abc"))
		case "/secondary":
			secondary.Add(1)
			_, _ = w.Write([]byte("xyz"))
		default:
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	view := &filer.ChunkView{ChunkSize: 3, ViewSize: 3}
	for _, path := range []string{"/missing", "/forbidden", "/short", "/primary"} {
		t.Run(path, func(t *testing.T) {
			secondary.Store(0)
			var out bytes.Buffer
			err := copyReplicaChunk([]string{server.URL + path, server.URL + "/secondary"}, "", view, func(data []byte) error {
				if path == "/primary" {
					return io.ErrClosedPipe
				}
				_, err := out.Write(data)
				return err
			})
			switch path {
			case "/missing":
				if err != nil || secondary.Load() != 1 || out.String() != "xyz" {
					t.Fatalf("missing did not recover: %v", err)
				}
				return
			case "/forbidden":
				if err == nil || out.Len() != 0 {
					t.Fatal("denied response accepted")
				}
			case "/short":
				if !errors.Is(err, io.ErrUnexpectedEOF) || out.String() != "ab" {
					t.Fatalf("partial read: %v", err)
				}
			case "/primary":
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("sink failure: %v", err)
				}
			}
			if secondary.Load() != 0 {
				t.Fatal("unsafe retry")
			}
		})
	}
}

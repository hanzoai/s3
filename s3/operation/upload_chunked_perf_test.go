package operation

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUploadReaderInChunks_SkipStreamMd5AndSingleChunkMd5(t *testing.T) {
	assignFunc := func(ctx context.Context, count int, expectedDataSize uint64) (*VolumeAssignRequest, *AssignResult, error) {
		return nil, &AssignResult{Fid: "1,abcd", Url: "127.0.0.1:8080", Count: 1}, nil
	}
	uploadFunc := func(ctx context.Context, data []byte, opt *UploadOption) (*UploadResult, error) {
		return &UploadResult{Size: uint32(len(data)), ContentMd5: opt.Md5}, nil
	}

	t.Run("single chunk populates SingleChunkMd5", func(t *testing.T) {
		payload := bytes.Repeat([]byte("hanzo-s3-ingest-"), 4096) // 64 KiB
		want := md5.Sum(payload)

		res, err := UploadReaderInChunks(context.Background(), bytes.NewReader(payload), &ChunkedUploadOption{
			ChunkSize:     128 * 1024,
			ExpectedSize:  int64(len(payload)),
			SkipStreamMd5: true,
			AssignFunc:    assignFunc,
			UploadFunc:    uploadFunc,
		})
		if err != nil {
			t.Fatalf("UploadReaderInChunks: %v", err)
		}
		if res.Md5Hash != nil {
			t.Fatalf("expected nil Md5Hash when SkipStreamMd5=true")
		}
		if !res.HasSingleChunkMd5 {
			t.Fatalf("expected HasSingleChunkMd5=true for single-chunk upload")
		}
		if res.SingleChunkMd5 != want {
			t.Fatalf("SingleChunkMd5 mismatch: got %x want %x", res.SingleChunkMd5, want)
		}
	})

	t.Run("multi chunk leaves HasSingleChunkMd5 false", func(t *testing.T) {
		payload := bytes.Repeat([]byte("0123456789abcdef"), 16384) // 256 KiB
		res, err := UploadReaderInChunks(context.Background(), bytes.NewReader(payload), &ChunkedUploadOption{
			ChunkSize:     128 * 1024,
			ExpectedSize:  int64(len(payload)),
			SkipStreamMd5: true,
			AssignFunc:    assignFunc,
			UploadFunc:    uploadFunc,
		})
		if err != nil {
			t.Fatalf("UploadReaderInChunks: %v", err)
		}
		if len(res.FileChunks) != 2 {
			t.Fatalf("expected 2 chunks, got %d", len(res.FileChunks))
		}
		if res.HasSingleChunkMd5 {
			t.Fatalf("expected HasSingleChunkMd5=false for multi-chunk upload")
		}
	})
}

func TestUploadBytes_ZeroCopyMultipartFraming(t *testing.T) {
	payload := bytes.Repeat([]byte("multipart-zero-copy-"), 4096)
	wantSum := md5.Sum(payload)
	wantMd5B64 := base64.StdEncoding.EncodeToString(wantSum[:])

	var gotBody []byte
	var gotMd5, gotContentType string
	var gotContentLength int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentLength = r.ContentLength
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		part, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotMd5 = part.Header.Get("Content-MD5")
		gotContentType = part.Header.Get("Content-Type")
		gotBody, err = io.ReadAll(part)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-MD5", gotMd5)
		w.Header().Set("ETag", `"test-etag"`)
		_ = json.NewEncoder(w).Encode(UploadResult{Size: uint32(len(gotBody))})
	}))
	defer srv.Close()

	u := newUploader(srv.Client())
	res, err := u.UploadData(context.Background(), payload, &UploadOption{
		UploadUrl: srv.URL + "/1,abcd",
		Filename:  "chunk.bin",
		MimeType:  "application/octet-stream",
		Md5:       wantMd5B64,
	})
	if err != nil {
		t.Fatalf("UploadData: %v", err)
	}
	if res.Size != uint32(len(payload)) {
		t.Fatalf("Size = %d, want %d", res.Size, len(payload))
	}
	if gotContentLength <= int64(len(payload)) {
		t.Fatalf("ContentLength = %d, expected > payload size %d", gotContentLength, len(payload))
	}
	if gotMd5 != wantMd5B64 {
		t.Fatalf("part Content-MD5 = %q, want %q", gotMd5, wantMd5B64)
	}
	if gotContentType != "application/octet-stream" {
		t.Fatalf("part Content-Type = %q, want application/octet-stream", gotContentType)
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("multipart payload mismatch: got %d bytes, want %d", len(gotBody), len(payload))
	}
}

func BenchmarkUploadReaderInChunks_8MiB(b *testing.B) {
	payload := make([]byte, 8*1024*1024)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	assignFunc := func(ctx context.Context, count int, expectedDataSize uint64) (*VolumeAssignRequest, *AssignResult, error) {
		return nil, &AssignResult{Fid: "1,bench", Url: "127.0.0.1:8080", Count: 1}, nil
	}
	uploadFunc := func(ctx context.Context, data []byte, opt *UploadOption) (*UploadResult, error) {
		return &UploadResult{Size: uint32(len(data)), ContentMd5: opt.Md5}, nil
	}

	for _, tc := range []struct {
		name          string
		skipStreamMd5 bool
	}{
		{name: "with_stream_md5", skipStreamMd5: false},
		{name: "skip_stream_md5", skipStreamMd5: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := UploadReaderInChunks(context.Background(), bytes.NewReader(payload), &ChunkedUploadOption{
					ChunkSize:     8 * 1024 * 1024,
					ExpectedSize:  int64(len(payload)),
					SkipStreamMd5: tc.skipStreamMd5,
					AssignFunc:    assignFunc,
					UploadFunc:    uploadFunc,
				}); err != nil {
					b.Fatalf("UploadReaderInChunks: %v", err)
				}
			}
		})
	}
}

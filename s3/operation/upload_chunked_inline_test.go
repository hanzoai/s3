package operation

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"sync/atomic"
	"testing"
)

func TestUploadReaderInChunksSmallInline(t *testing.T) {
	payload := []byte("loop2\x00\x00\x00\x00\x00\x00\x00\x03\x42\x00\x00\x00\x00\x00\x00\x00\x01dgx#1c4a287ccea8")
	var assignCalls atomic.Int32

	res, err := UploadReaderInChunks(context.Background(), bytes.NewReader(payload), &ChunkedUploadOption{
		ChunkSize:       8 * 1024 * 1024,
		SmallFileLimit:  4 * 1024,
		SaveSmallInline: true,
		AssignFunc: func(ctx context.Context, count int, expectedDataSize uint64) (*VolumeAssignRequest, *AssignResult, error) {
			assignCalls.Add(1)
			t.Fatalf("AssignFunc must not be called for inline small object (%d bytes)", len(payload))
			return nil, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("UploadReaderInChunks inline: %v", err)
	}
	if assignCalls.Load() != 0 {
		t.Fatalf("expected 0 AssignFunc calls, got %d", assignCalls.Load())
	}
	if len(res.FileChunks) != 0 {
		t.Fatalf("expected 0 FileChunks for inline object, got %d", len(res.FileChunks))
	}
	if res.TotalSize != int64(len(payload)) {
		t.Fatalf("TotalSize = %d, want %d", res.TotalSize, len(payload))
	}
	if !bytes.Equal(res.SmallContent, payload) {
		t.Fatalf("SmallContent mismatch: got %x, want %x", res.SmallContent, payload)
	}
	wantMD5 := md5.Sum(payload)
	if got := hex.EncodeToString(res.Md5Hash.Sum(nil)); got != hex.EncodeToString(wantMD5[:]) {
		t.Fatalf("MD5 mismatch: got %s, want %x", got, wantMD5)
	}
}

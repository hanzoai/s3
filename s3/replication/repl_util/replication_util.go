package repl_util

import (
	"context"
	"io"

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/replication/source"
	util_http "hanzo.ai/s3/s3/util/http"
)

// CopyFromChunkViews copies chunk data with optional SSE decryption.
// If entry has SSE-encrypted chunks, data is decrypted before writing.
func CopyFromChunkViews(chunkViews *filer.IntervalList[*filer.ChunkView], filerSource *source.FilerSource, writeFunc func(data []byte) error, entry *filer_pb.Entry) error {
	if entry != nil {
		sseType, err := detectSSEType(entry)
		if err != nil {
			return err
		}
		if sseType != filer_pb.SSEType_NONE {
			return copyWithDecryption(filerSource, entry, writeFunc)
		}
	}
	return copyChunkViews(chunkViews, filerSource, writeFunc)
}

func copyWithDecryption(filerSource *source.FilerSource, entry *filer_pb.Entry, writeFunc func(data []byte) error) error {
	reader := filer.NewFileReader(filerSource, entry)
	decrypted, err := MaybeDecryptReader(reader, entry)
	if err != nil {
		CloseReader(reader)
		return err
	}
	defer CloseMaybeDecryptedReader(reader, decrypted)
	buf := make([]byte, 128*1024)
	for {
		n, readErr := decrypted.Read(buf)
		if n > 0 {
			if writeErr := writeFunc(buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// CloseReader closes r if it implements io.Closer.
func CloseReader(r io.Reader) {
	if closer, ok := r.(io.Closer); ok {
		closer.Close()
	}
}

// CloseMaybeDecryptedReader closes the decrypted reader if it implements io.Closer,
// otherwise falls back to closing the original reader.
func CloseMaybeDecryptedReader(original, decrypted io.Reader) {
	if closer, ok := decrypted.(io.Closer); ok {
		closer.Close()
	} else {
		CloseReader(original)
	}
}

func copyChunkViews(chunkViews *filer.IntervalList[*filer.ChunkView], filerSource *source.FilerSource, writeFunc func(data []byte) error) error {

	for x := chunkViews.Front(); x != nil; x = x.Next {
		chunk := x.Value

		fileUrls, err := filerSource.LookupFileId(context.Background(), chunk.FileId)
		if err != nil {
			return err
		}

		if err := copyReplicaChunk(fileUrls, filer.JwtForVolumeServer(chunk.FileId), chunk, writeFunc); err != nil {
			return err
		}
	}
	return nil
}

// The sink cannot rewind. Only a retryable failure before the first write
// can move to another source without duplicating or splicing output.
func copyReplicaChunk(urls []string, jwt string, chunk *filer.ChunkView, writeFunc func([]byte) error) error {
	lastErr := util_http.ErrNoChunkLocations
	for _, location := range urls {
		var writeErr error
		var wrote bool
		retry, err := util_http.ReadUrlAsStream(context.Background(), location, jwt, chunk.CipherKey, chunk.IsGzipped, chunk.IsFullChunk(), chunk.OffsetInChunk, int(chunk.ViewSize), func(data []byte) {
			if writeErr == nil {
				wrote = true
				writeErr = writeFunc(data)
			}
		})
		if writeErr != nil {
			return writeErr
		}
		if err == nil || !retry || wrote {
			return err
		}
		lastErr = err
	}
	return lastErr
}

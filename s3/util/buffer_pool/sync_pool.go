package buffer_pool

import (
	"bytes"
	"sync"
)

// maxRetainedBufferCap caps the capacity of buffers we hand back to the
// sync.Pool. Sized at 9 MiB to retain Hanzo S3's standard 8 MiB upload chunks
// (plus multipart framing) without per-request heap churn, while still dropping
// oversized buffers (e.g. 64 MiB UploadPartCopy chunks, #6541) so RSS recedes.
const maxRetainedBufferCap = 9 * 1024 * 1024

var syncPool = sync.Pool{
	New: func() interface{} {
		return new(bytes.Buffer)
	},
}

func SyncPoolGetBuffer() *bytes.Buffer {
	return syncPool.Get().(*bytes.Buffer)
}

func SyncPoolPutBuffer(buffer *bytes.Buffer) {
	if buffer == nil {
		return
	}
	if buffer.Cap() > maxRetainedBufferCap {
		// Drop the buffer; let GC reclaim the oversized backing array.
		return
	}
	buffer.Reset()
	syncPool.Put(buffer)
}

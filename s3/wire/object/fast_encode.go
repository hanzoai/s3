// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package objectwire

import (
	"encoding/binary"
	"math/bits"
	"sync"

	zap "zap-proto.io/go"
)

const (
	minWireBufShift = 8  // 256 B
	maxWireBufShift = 23 // 8 MiB (covers single-chunk PutObject / UploadPart)
)

var wireBufPools [maxWireBufShift - minWireBufShift + 1]sync.Pool

func wireBufBucket(n int) int {
	if n <= 1<<minWireBufShift {
		return 0
	}
	shift := bits.Len(uint(n - 1))
	if shift > maxWireBufShift {
		return -1
	}
	return shift - minWireBufShift
}

// GetBuf returns a byte slice of length n backed by a size-classed pool when
// n <= 8 MiB (returned *[]byte must be passed to PutBuf once the caller is
// done). For n > 8 MiB it allocates a fresh slice with a nil pool token.
func GetBuf(n int) ([]byte, *[]byte) {
	if n == 0 {
		return nil, nil
	}
	idx := wireBufBucket(n)
	if idx < 0 {
		return make([]byte, n), nil
	}
	if v := wireBufPools[idx].Get(); v != nil {
		p := v.(*[]byte)
		return (*p)[:n], p
	}
	b := make([]byte, 1<<(idx+minWireBufShift))
	p := &b
	return b[:n], p
}

// PutBuf returns a buffer obtained from GetBuf to its size-classed pool.
func PutBuf(p *[]byte) {
	if p == nil {
		return
	}
	c := cap(*p)
	if c < 1<<minWireBufShift || c > 1<<maxWireBufShift || c&(c-1) != 0 {
		return
	}
	idx := bits.TrailingZeros(uint(c)) - minWireBufShift
	wireBufPools[idx].Put(p)
}

func align8(n int) int {
	return (n + 7) &^ 7
}

// flatEnc writes a ZAP v1 message into a pre-sized byte slice in a single pass
// with zero intermediate copies and zero builder heap allocations.
type flatEnc struct {
	buf  []byte
	tail int
}

func initFlatEnc(buf []byte, fixedSize int) flatEnc {
	// Zero header + fixed section so unset fields hold canonical zero values
	// even when buf came from a sync.Pool.
	clear(buf[:zap.HeaderSize+fixedSize])
	buf[0] = 'Z'
	buf[1] = 'A'
	buf[2] = 'P'
	buf[3] = 0
	binary.LittleEndian.PutUint16(buf[4:6], zap.Version1)
	binary.LittleEndian.PutUint32(buf[8:12], zap.HeaderSize)
	return flatEnc{buf: buf, tail: zap.HeaderSize + fixedSize}
}

func (e *flatEnc) finish() []byte {
	binary.LittleEndian.PutUint32(e.buf[12:16], uint32(e.tail))
	return e.buf[:e.tail]
}

func (e *flatEnc) setBool(off int, v bool) {
	if v {
		e.buf[zap.HeaderSize+off] = 1
	}
}

func (e *flatEnc) setUint32(off int, v uint32) {
	if v != 0 {
		binary.LittleEndian.PutUint32(e.buf[zap.HeaderSize+off:], v)
	}
}

func (e *flatEnc) setInt64(off int, v int64) {
	if v != 0 {
		binary.LittleEndian.PutUint64(e.buf[zap.HeaderSize+off:], uint64(v))
	}
}

func (e *flatEnc) setText(off int, s string) {
	if len(s) == 0 {
		return
	}
	fieldAbs := zap.HeaderSize + off
	pos := e.tail
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(pos-fieldAbs))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(len(s)))
	copy(e.buf[pos:], s)
	e.tail = pos + len(s)
}

func (e *flatEnc) setBytes(off int, b []byte) {
	if len(b) == 0 {
		return
	}
	fieldAbs := zap.HeaderSize + off
	pos := e.tail
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(pos-fieldAbs))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(len(b)))
	copy(e.buf[pos:], b)
	e.tail = pos + len(b)
}

func (e *flatEnc) alignTail() {
	aligned := align8(e.tail)
	if aligned > e.tail {
		clear(e.buf[e.tail:aligned])
		e.tail = aligned
	}
}

func (e *flatEnc) startList(off, count int) {
	e.alignTail()
	fieldAbs := zap.HeaderSize + off
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(e.tail-fieldAbs))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(count))
}

func (e *flatEnc) appendRawListElem(n int) []byte {
	binary.LittleEndian.PutUint32(e.buf[e.tail:], uint32(n))
	start := e.tail + 4
	e.tail = start + n
	return e.buf[start:e.tail]
}

// --- Exact size & inline writers for nested list elements ---

func metadataEntryEncodedSize(in MetadataEntryInput) int {
	return zap.HeaderSize + metadataEntrySize + len(in.Key) + len(in.Value)
}

func writeMetadataEntryInto(dst []byte, in MetadataEntryInput) []byte {
	e := initFlatEnc(dst, metadataEntrySize)
	e.setText(metadataEntryKeyOff, in.Key)
	e.setText(metadataEntryValueOff, in.Value)
	return e.finish()
}

func metadataListPayloadSize(entries []MetadataEntryInput) int {
	total := 0
	for i := range entries {
		total += 4 + metadataEntryEncodedSize(entries[i])
	}
	return total
}

func (e *flatEnc) writeMetadataList(off int, entries []MetadataEntryInput) {
	if len(entries) == 0 {
		return
	}
	e.startList(off, len(entries))
	for i := range entries {
		n := metadataEntryEncodedSize(entries[i])
		writeMetadataEntryInto(e.appendRawListElem(n), entries[i])
	}
}

func bucketInfoEncodedSize(in BucketInfoInput) int {
	return zap.HeaderSize + bucketInfoSize + len(in.Name)
}

func writeBucketInfoInto(dst []byte, in BucketInfoInput) []byte {
	e := initFlatEnc(dst, bucketInfoSize)
	e.setText(bucketInfoNameOff, in.Name)
	e.setInt64(bucketInfoCreationDateUnixOff, in.CreationDateUnix)
	return e.finish()
}

func objectInfoEncodedSize(in ObjectInfoInput) int {
	n := zap.HeaderSize + objectInfoFixedSize
	if len(in.Metadata) > 0 {
		n += metadataListPayloadSize(in.Metadata)
	}
	n += len(in.Key) + len(in.Etag) + len(in.ContentType) + len(in.CacheControl)
	return n
}

func writeObjectInfoInto(dst []byte, in ObjectInfoInput) []byte {
	e := initFlatEnc(dst, objectInfoFixedSize)
	e.writeMetadataList(objectInfoMetadataOff, in.Metadata)
	e.setText(objectInfoKeyOff, in.Key)
	e.setText(objectInfoEtagOff, in.Etag)
	e.setText(objectInfoContentTypeOff, in.ContentType)
	e.setText(objectInfoCacheControlOff, in.CacheControl)
	e.setInt64(objectInfoSizeOff, in.Size)
	e.setInt64(objectInfoLastModifiedUnixOff, in.LastModifiedUnix)
	e.setInt64(objectInfoLastModifiedUnixNsOff, in.LastModifiedUnixNs)
	return e.finish()
}

func completedPartEncodedSize(in CompletedPartInput) int {
	return zap.HeaderSize + completedPartSize + len(in.Etag)
}

func writeCompletedPartInto(dst []byte, in CompletedPartInput) []byte {
	e := initFlatEnc(dst, completedPartSize)
	e.setUint32(completedPartNumberOff, in.PartNumber)
	e.setText(completedPartEtagOff, in.Etag)
	return e.finish()
}

func partInfoEncodedSize(in PartInfoInput) int {
	return zap.HeaderSize + partInfoFixedSize + len(in.Etag)
}

func writePartInfoInto(dst []byte, in PartInfoInput) []byte {
	e := initFlatEnc(dst, partInfoFixedSize)
	e.setUint32(partInfoNumberOff, in.PartNumber)
	e.setText(partInfoEtagOff, in.Etag)
	e.setInt64(partInfoSizeOff, in.Size)
	e.setInt64(partInfoLastModifiedUnixOff, in.LastModifiedUnix)
	return e.finish()
}

// --- Pooled encoders for hot client-side requests ---
// Callers MUST release the returned *[]byte via PutBuf after the synchronous
// RPC completes.

func encodeGetObjectRequestInto(buf []byte, in GetObjectRequestInput) []byte {
	e := initFlatEnc(buf, getObjectRequestSize)
	e.setText(getObjectRequestBucketOff, in.Bucket)
	e.setText(getObjectRequestKeyOff, in.Key)
	e.setInt64(getObjectRequestRangeStartOff, in.RangeStart)
	e.setInt64(getObjectRequestRangeEndOff, in.RangeEnd)
	e.setBool(getObjectRequestHasRangeOff, in.HasRange)
	e.setText(getObjectRequestIfMatchOff, in.IfMatch)
	e.setText(getObjectRequestIfNoneMatchOff, in.IfNoneMatch)
	e.setInt64(getObjectRequestMaxBytesOff, in.MaxBytes)
	e.setBool(getObjectRequestHasMaxBytesOff, in.HasMaxBytes)
	e.setBool(getObjectRequestExactRangeOff, in.ExactRange)
	return e.finish()
}

func getObjectRequestEncodedSize(in GetObjectRequestInput) int {
	return zap.HeaderSize + getObjectRequestSize + len(in.Bucket) + len(in.Key) + len(in.IfMatch) + len(in.IfNoneMatch)
}

// EncodeGetObjectRequest encodes in into a pooled buffer.
func EncodeGetObjectRequest(in GetObjectRequestInput) ([]byte, *[]byte) {
	buf, tok := GetBuf(getObjectRequestEncodedSize(in))
	return encodeGetObjectRequestInto(buf, in), tok
}

func putObjectRequestEncodedSize(in PutObjectRequestInput) int {
	n := zap.HeaderSize + putObjectRequestSize
	if len(in.Metadata) > 0 {
		n += metadataListPayloadSize(in.Metadata)
	}
	n += len(in.Bucket) + len(in.Key) + len(in.Data) + len(in.ContentType) + len(in.CacheControl) + len(in.IfMatch) + len(in.IfNoneMatch)
	return n
}

func encodePutObjectRequestInto(buf []byte, in PutObjectRequestInput) []byte {
	e := initFlatEnc(buf, putObjectRequestSize)
	e.writeMetadataList(putObjectRequestMetadataOff, in.Metadata)
	e.setText(putObjectRequestBucketOff, in.Bucket)
	e.setText(putObjectRequestKeyOff, in.Key)
	e.setBytes(putObjectRequestDataOff, in.Data)
	e.setText(putObjectRequestContentTypeOff, in.ContentType)
	e.setText(putObjectRequestCacheControlOff, in.CacheControl)
	e.setText(putObjectRequestIfMatchOff, in.IfMatch)
	e.setText(putObjectRequestIfNoneMatchOff, in.IfNoneMatch)
	return e.finish()
}

// EncodePutObjectRequest encodes in into a pooled buffer.
func EncodePutObjectRequest(in PutObjectRequestInput) ([]byte, *[]byte) {
	buf, tok := GetBuf(putObjectRequestEncodedSize(in))
	return encodePutObjectRequestInto(buf, in), tok
}

func statObjectRequestEncodedSize(in StatObjectRequestInput) int {
	return zap.HeaderSize + statObjectRequestSize + len(in.Bucket) + len(in.Key)
}

func encodeStatObjectRequestInto(buf []byte, in StatObjectRequestInput) []byte {
	e := initFlatEnc(buf, statObjectRequestSize)
	e.setText(statObjectRequestBucketOff, in.Bucket)
	e.setText(statObjectRequestKeyOff, in.Key)
	return e.finish()
}

// EncodeStatObjectRequest encodes in into a pooled buffer.
func EncodeStatObjectRequest(in StatObjectRequestInput) ([]byte, *[]byte) {
	buf, tok := GetBuf(statObjectRequestEncodedSize(in))
	return encodeStatObjectRequestInto(buf, in), tok
}

func deleteObjectRequestEncodedSize(in DeleteObjectRequestInput) int {
	return zap.HeaderSize + deleteObjectRequestSize + len(in.Bucket) + len(in.Key)
}

func encodeDeleteObjectRequestInto(buf []byte, in DeleteObjectRequestInput) []byte {
	e := initFlatEnc(buf, deleteObjectRequestSize)
	e.setText(deleteObjectRequestBucketOff, in.Bucket)
	e.setText(deleteObjectRequestKeyOff, in.Key)
	return e.finish()
}

// EncodeDeleteObjectRequest encodes in into a pooled buffer.
func EncodeDeleteObjectRequest(in DeleteObjectRequestInput) ([]byte, *[]byte) {
	buf, tok := GetBuf(deleteObjectRequestEncodedSize(in))
	return encodeDeleteObjectRequestInto(buf, in), tok
}

func bucketExistsRequestEncodedSize(in BucketExistsRequestInput) int {
	return zap.HeaderSize + bucketExistsRequestSize + len(in.Bucket)
}

func encodeBucketExistsRequestInto(buf []byte, in BucketExistsRequestInput) []byte {
	e := initFlatEnc(buf, bucketExistsRequestSize)
	e.setText(bucketExistsRequestBucketOff, in.Bucket)
	return e.finish()
}

// EncodeBucketExistsRequest encodes in into a pooled buffer.
func EncodeBucketExistsRequest(in BucketExistsRequestInput) ([]byte, *[]byte) {
	buf, tok := GetBuf(bucketExistsRequestEncodedSize(in))
	return encodeBucketExistsRequestInto(buf, in), tok
}

func listObjectsRequestEncodedSize(in ListObjectsRequestInput) int {
	return zap.HeaderSize + listObjectsRequestSize + len(in.Bucket) + len(in.Prefix) + len(in.Delimiter) + len(in.Marker)
}

func encodeListObjectsRequestInto(buf []byte, in ListObjectsRequestInput) []byte {
	e := initFlatEnc(buf, listObjectsRequestSize)
	e.setText(listObjectsRequestBucketOff, in.Bucket)
	e.setText(listObjectsRequestPrefixOff, in.Prefix)
	e.setText(listObjectsRequestDelimiterOff, in.Delimiter)
	e.setText(listObjectsRequestMarkerOff, in.Marker)
	e.setUint32(listObjectsRequestMaxKeysOff, in.MaxKeys)
	return e.finish()
}

// EncodeListObjectsRequest encodes in into a pooled buffer.
func EncodeListObjectsRequest(in ListObjectsRequestInput) ([]byte, *[]byte) {
	buf, tok := GetBuf(listObjectsRequestEncodedSize(in))
	return encodeListObjectsRequestInto(buf, in), tok
}

func uploadPartRequestEncodedSize(in UploadPartRequestInput) int {
	return zap.HeaderSize + uploadPartRequestSize + len(in.Bucket) + len(in.Key) + len(in.UploadId) + len(in.Data)
}

func encodeUploadPartRequestInto(buf []byte, in UploadPartRequestInput) []byte {
	e := initFlatEnc(buf, uploadPartRequestSize)
	e.setText(uploadPartRequestBucketOff, in.Bucket)
	e.setText(uploadPartRequestKeyOff, in.Key)
	e.setText(uploadPartRequestUploadIdOff, in.UploadId)
	e.setBytes(uploadPartRequestDataOff, in.Data)
	e.setUint32(uploadPartRequestPartNumberOff, in.PartNumber)
	return e.finish()
}

// EncodeUploadPartRequest encodes in into a pooled buffer.
func EncodeUploadPartRequest(in UploadPartRequestInput) ([]byte, *[]byte) {
	buf, tok := GetBuf(uploadPartRequestEncodedSize(in))
	return encodeUploadPartRequestInto(buf, in), tok
}

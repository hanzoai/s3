// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// memStore is a thread-safe in-memory ObjectStore for unit round-trip tests.
type memStore struct {
	mu      sync.RWMutex
	buckets map[string]time.Time
	objs    map[string]map[string]memObj
	uploads map[string]memUpload
	nextUp  int
}

type memObj struct {
	data []byte
	info ObjectInfo
}

type memUpload struct {
	bucket string
	key    string
	opts   PutOptions
	parts  map[uint32]memPart
}

type memPart struct {
	data []byte
	info PartInfo
}

func newMemStore() *memStore {
	return &memStore{
		buckets: map[string]time.Time{"blobs": time.Now().UTC()},
		objs:    map[string]map[string]memObj{"blobs": {}},
		uploads: map[string]memUpload{},
	}
}

func (m *memStore) BucketExists(_ context.Context, bucket string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.buckets[bucket]
	return ok, nil
}

func (m *memStore) MakeBucket(_ context.Context, bucket, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucket]; ok {
		return ErrBucketAlreadyOwnedByYou
	}
	m.buckets[bucket] = time.Now().UTC()
	m.objs[bucket] = map[string]memObj{}
	return nil
}

func (m *memStore) ListBuckets(_ context.Context) ([]BucketInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]BucketInfo, 0, len(m.buckets))
	for name, ts := range m.buckets {
		out = append(out, BucketInfo{Name: name, CreationDate: ts})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *memStore) RemoveBucket(_ context.Context, bucket string, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucket]; !ok {
		return ErrNoSuchBucket
	}
	if !force && len(m.objs[bucket]) > 0 {
		return ErrBucketNotEmpty
	}
	delete(m.buckets, bucket)
	delete(m.objs, bucket)
	return nil
}

func (m *memStore) Stat(_ context.Context, bucket, key string) (ObjectInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.objs[bucket]
	if !ok {
		return ObjectInfo{}, ErrNoSuchBucket
	}
	o, ok := b[key]
	if !ok {
		return ObjectInfo{}, ErrNoSuchKey
	}
	return o.info, nil
}

func (m *memStore) Get(_ context.Context, bucket, key string, opts GetOptions) (GetResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.objs[bucket]
	if !ok {
		return GetResult{}, ErrNoSuchBucket
	}
	o, ok := b[key]
	if !ok {
		return GetResult{}, ErrNoSuchKey
	}
	totalSize := int64(len(o.data))
	if opts.HasMaxBytes {
		if opts.MaxBytes < 0 {
			return GetResult{}, Errorf(ErrInvalidArgument, "max_bytes %d must be non-negative", opts.MaxBytes)
		}
		if totalSize > opts.MaxBytes {
			return GetResult{}, Errorf(ErrEntityTooLarge, "object %q size %d exceeds max_bytes %d", key, totalSize, opts.MaxBytes)
		}
	}
	if opts.ExactRange && opts.HasRange {
		if opts.RangeStart < 0 || opts.RangeEnd < opts.RangeStart || opts.RangeEnd >= totalSize {
			return GetResult{}, Errorf(ErrInvalidRange, "range %d-%d out of bounds for object size %d", opts.RangeStart, opts.RangeEnd, totalSize)
		}
	}
	start, end, isPartial, err := resolveByteRange(opts, totalSize)
	if err != nil {
		return GetResult{}, err
	}
	var data []byte
	if len(o.data) > 0 {
		data = append([]byte(nil), o.data[start:end+1]...)
	}
	res := GetResult{ObjectInfo: o.info, Data: data, IsPartial: isPartial}
	if isPartial {
		res.ContentRangeStart = start
		res.ContentRangeEnd = end
	}
	return res, nil
}

func (m *memStore) Put(_ context.Context, bucket, key string, data []byte, opts PutOptions) (PutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[bucket]
	if !ok {
		return PutResult{}, ErrNoSuchBucket
	}
	existing, exists := b[key]
	if opts.IfNoneMatch == "*" && exists {
		return PutResult{}, ErrPreconditionFailed
	}
	if opts.IfMatch != "" && (!exists || normalizeETag(existing.info.ETag) != normalizeETag(opts.IfMatch)) {
		return PutResult{}, ErrPreconditionFailed
	}
	sum := md5.Sum(data)
	etag := hex.EncodeToString(sum[:])
	now := time.Now().UTC()
	ct := opts.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	b[key] = memObj{
		data: append([]byte(nil), data...),
		info: ObjectInfo{
			Key:          key,
			Size:         int64(len(data)),
			ETag:         etag,
			ContentType:  ct,
			CacheControl: opts.CacheControl,
			Metadata:     opts.Metadata,
			LastModified: now,
		},
	}
	return PutResult{ETag: etag, Size: int64(len(data)), LastModified: now}, nil
}

func (m *memStore) Delete(_ context.Context, bucket, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[bucket]
	if !ok {
		return false, ErrNoSuchBucket
	}
	if _, exists := b[key]; !exists {
		return false, nil
	}
	delete(b, key)
	return true, nil
}

func (m *memStore) List(_ context.Context, bucket string, opts ListOptions) (ListResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.objs[bucket]
	if !ok {
		return ListResult{}, ErrNoSuchBucket
	}
	maxKeys := int(opts.MaxKeys)
	if maxKeys <= 0 {
		maxKeys = defaultMaxKeys
	}
	var items []listItem
	seen := map[string]struct{}{}
	for k, o := range b {
		if !strings.HasPrefix(k, opts.Prefix) {
			continue
		}
		if opts.Delimiter != "" {
			rest := k[len(opts.Prefix):]
			if idx := strings.Index(rest, opts.Delimiter); idx >= 0 {
				cp := opts.Prefix + rest[:idx+len(opts.Delimiter)]
				if cp > opts.Marker {
					if _, dup := seen[cp]; !dup {
						seen[cp] = struct{}{}
						items = append(items, listItem{key: cp, isPrefix: true})
					}
				}
				continue
			}
		}
		if k > opts.Marker {
			items = append(items, listItem{key: k, info: o.info})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })
	res := ListResult{}
	if len(items) > maxKeys {
		res.IsTruncated = true
		items = items[:maxKeys]
		res.NextMarker = items[len(items)-1].key
	}
	for _, it := range items {
		if it.isPrefix {
			res.CommonPrefixes = append(res.CommonPrefixes, it.key)
		} else {
			res.Objects = append(res.Objects, it.info)
		}
	}
	return res, nil
}

func (m *memStore) CreateMultipartUpload(_ context.Context, bucket, key string, opts PutOptions) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucket]; !ok {
		return "", ErrNoSuchBucket
	}
	m.nextUp++
	id := fmt.Sprintf("up-%d", m.nextUp)
	m.uploads[id] = memUpload{bucket: bucket, key: key, opts: opts, parts: map[uint32]memPart{}}
	return id, nil
}

func (m *memStore) UploadPart(_ context.Context, bucket, key, uploadID string, partNumber uint32, data []byte) (PartInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return PartInfo{}, ErrNoSuchUpload
	}
	sum := md5.Sum(data)
	pi := PartInfo{PartNumber: partNumber, ETag: hex.EncodeToString(sum[:]), Size: int64(len(data)), LastModified: time.Now().UTC()}
	up.parts[partNumber] = memPart{data: append([]byte(nil), data...), info: pi}
	return pi, nil
}

func (m *memStore) CompleteMultipartUpload(_ context.Context, bucket, key, uploadID string, parts []CompletedPart) (PutResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return PutResult{}, ErrNoSuchUpload
	}
	var buf bytes.Buffer
	h := md5.New()
	for _, p := range parts {
		mp, ok := up.parts[p.PartNumber]
		if !ok || normalizeETag(mp.info.ETag) != normalizeETag(p.ETag) {
			return PutResult{}, ErrInvalidPart
		}
		buf.Write(mp.data)
		raw, _ := hex.DecodeString(mp.info.ETag)
		h.Write(raw)
	}
	etag := fmt.Sprintf("%x-%d", h.Sum(nil), len(parts))
	now := time.Now().UTC()
	data := buf.Bytes()
	m.objs[bucket][key] = memObj{
		data: data,
		info: ObjectInfo{Key: key, Size: int64(len(data)), ETag: etag, ContentType: up.opts.ContentType, CacheControl: up.opts.CacheControl, Metadata: up.opts.Metadata, LastModified: now},
	}
	delete(m.uploads, uploadID)
	return PutResult{ETag: etag, Size: int64(len(data)), LastModified: now}, nil
}

func (m *memStore) AbortMultipartUpload(_ context.Context, bucket, key, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return ErrNoSuchUpload
	}
	delete(m.uploads, uploadID)
	return nil
}

func (m *memStore) ListParts(_ context.Context, bucket, key, uploadID string, marker, maxParts uint32) (ListPartsResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	up, ok := m.uploads[uploadID]
	if !ok || up.bucket != bucket || up.key != key {
		return ListPartsResult{}, ErrNoSuchUpload
	}
	var out []PartInfo
	for pn, mp := range up.parts {
		if pn > marker {
			out = append(out, mp.info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PartNumber < out[j].PartNumber })
	res := ListPartsResult{Parts: out}
	if maxParts > 0 && len(out) > int(maxParts) {
		res.IsTruncated = true
		res.Parts = out[:maxParts]
		res.NextPartNumberMarker = res.Parts[len(res.Parts)-1].PartNumber
	}
	return res, nil
}

// TestRoundTrip proves Put then Get over the canonical zap-proto.io/go
// transport across a real TCP socket: the bytes cross the wire as ZAP RPC
// envelopes carrying zero-copy objectwire payloads — no HTTP, no protobuf.
func TestRoundTrip(t *testing.T) {
	store := newMemStore()

	srv, err := Serve("tcp", "127.0.0.1:0", store)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	defer srv.Close()

	cli, err := Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cli.Close()

	if err := cli.Ready(context.Background()); err != nil {
		t.Fatalf("Ready: %v", err)
	}

	want := []byte("the bytes are the message")
	etag, err := cli.PutObject("blobs", "team-go/x.bin", want, "application/octet-stream")
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	sum := md5.Sum(want)
	if etag != hex.EncodeToString(sum[:]) {
		t.Fatalf("PutObject etag = %q, want %q", etag, hex.EncodeToString(sum[:]))
	}

	got, ct, getEtag, err := cli.GetObject("blobs", "team-go/x.bin")
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("GetObject data = %q, want %q", got, want)
	}
	if ct != "application/octet-stream" {
		t.Fatalf("GetObject contentType = %q", ct)
	}
	if getEtag != etag {
		t.Fatalf("GetObject etag = %q, want %q", getEtag, etag)
	}
}

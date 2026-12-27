// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package objectwire

import (
	"fmt"
	"testing"
)

func BenchmarkNewGetObjectRequest(b *testing.B) {
	in := GetObjectRequestInput{
		Bucket: "prod-checkpoints",
		Key:    "zen7/35b/layer-02/weights.safetensors",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		buf := NewGetObjectRequest(in)
		if len(buf) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkNewStatObjectRequest(b *testing.B) {
	in := StatObjectRequestInput{
		Bucket: "prod-checkpoints",
		Key:    "zen7/35b/layer-02/weights.safetensors",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		buf := NewStatObjectRequest(in)
		if len(buf) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkNewStatObjectResponse(b *testing.B) {
	in := StatObjectResponseInput{
		Key:                "zen7/35b/layer-02/weights.safetensors",
		Etag:               "d41d8cd98f00b204e9800998ecf8427e",
		ContentType:        "application/octet-stream",
		CacheControl:       "public, max-age=31536000",
		Size:               64 * 1024,
		LastModifiedUnix:   1798300000,
		LastModifiedUnixNs: 1798300000123456789,
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		buf := NewStatObjectResponse(in)
		if len(buf) == 0 {
			b.Fatal("empty")
		}
	}
}

func BenchmarkNewPutObjectResponse(b *testing.B) {
	in := PutObjectResponseInput{
		Etag:               "d41d8cd98f00b204e9800998ecf8427e",
		Size:               64 * 1024,
		LastModifiedUnix:   1798300000,
		LastModifiedUnixNs: 1798300000123456789,
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		buf := NewPutObjectResponse(in)
		if len(buf) == 0 {
			b.Fatal("empty")
		}
	}
}

func benchmarkNewGetObjectResponse(b *testing.B, size int) {
	payload := make([]byte, size)
	in := GetObjectResponseInput{
		Data:               payload,
		ContentType:        "application/octet-stream",
		Etag:               "d41d8cd98f00b204e9800998ecf8427e",
		Size:               int64(size),
		LastModifiedUnix:   1798300000,
		LastModifiedUnixNs: 1798300000123456789,
	}
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf := NewGetObjectResponse(in)
		if len(buf) < size {
			b.Fatal("short")
		}
	}
}

func BenchmarkNewGetObjectResponse_4KiB(b *testing.B)  { benchmarkNewGetObjectResponse(b, 4*1024) }
func BenchmarkNewGetObjectResponse_64KiB(b *testing.B) { benchmarkNewGetObjectResponse(b, 64*1024) }
func BenchmarkNewGetObjectResponse_4MiB(b *testing.B)  { benchmarkNewGetObjectResponse(b, 4*1024*1024) }

func benchmarkNewPutObjectRequest(b *testing.B, size int) {
	payload := make([]byte, size)
	in := PutObjectRequestInput{
		Bucket:      "prod-checkpoints",
		Key:         "zen7/35b/layer-02/weights.safetensors",
		Data:        payload,
		ContentType: "application/octet-stream",
	}
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf := NewPutObjectRequest(in)
		if len(buf) < size {
			b.Fatal("short")
		}
	}
}

func BenchmarkNewPutObjectRequest_4KiB(b *testing.B)  { benchmarkNewPutObjectRequest(b, 4*1024) }
func BenchmarkNewPutObjectRequest_64KiB(b *testing.B) { benchmarkNewPutObjectRequest(b, 64*1024) }
func BenchmarkNewPutObjectRequest_4MiB(b *testing.B)  { benchmarkNewPutObjectRequest(b, 4*1024*1024) }

func BenchmarkNewListObjectsResponse_100(b *testing.B) {
	objs := make([]ObjectInfoInput, 100)
	for i := range objs {
		objs[i] = ObjectInfoInput{
			Key:                fmt.Sprintf("repos/hanzoai/s3/objects/%02x/%08x", i%256, i),
			Etag:               "d41d8cd98f00b204e9800998ecf8427e",
			ContentType:        "application/octet-stream",
			Size:               4096,
			LastModifiedUnix:   1798300000,
			LastModifiedUnixNs: 1798300000123456789,
		}
	}
	in := ListObjectsResponseInput{Objects: objs}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf := NewListObjectsResponse(in)
		if len(buf) == 0 {
			b.Fatal("empty")
		}
	}
}

// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package objectwire

import "testing"

func TestVFSContractFieldsRoundTrip(t *testing.T) {
	const ns int64 = 1766798400_123456789
	const sec int64 = 1766798400

	// GetObjectRequest: MaxBytes, HasMaxBytes, ExactRange.
	rawReq := NewGetObjectRequest(GetObjectRequestInput{
		Bucket:      "vfs",
		Key:         "pack/aa/01",
		HasRange:    true,
		RangeStart:  10,
		RangeEnd:    19,
		HasMaxBytes: true,
		MaxBytes:    1024,
		ExactRange:  true,
	})
	req, err := WrapGetObjectRequest(rawReq)
	if err != nil {
		t.Fatalf("WrapGetObjectRequest: %v", err)
	}
	if !req.HasMaxBytes() || req.MaxBytes() != 1024 || !req.ExactRange() || !req.HasRange() || req.RangeStart() != 10 || req.RangeEnd() != 19 {
		t.Fatalf("GetObjectRequest mismatch: hasMax=%v max=%d exact=%v hasRange=%v range=%d..%d",
			req.HasMaxBytes(), req.MaxBytes(), req.ExactRange(), req.HasRange(), req.RangeStart(), req.RangeEnd())
	}

	// GetObjectResponse: LastModifiedUnixNs.
	rawGet := NewGetObjectResponse(GetObjectResponseInput{
		Data:               []byte("hello"),
		Etag:               "abc",
		Size:               5,
		LastModifiedUnix:   sec,
		LastModifiedUnixNs: ns,
	})
	gr, err := WrapGetObjectResponse(rawGet)
	if err != nil {
		t.Fatalf("WrapGetObjectResponse: %v", err)
	}
	if gr.LastModifiedUnix() != sec || gr.LastModifiedUnixNs() != ns {
		t.Fatalf("GetObjectResponse timestamps: sec=%d ns=%d", gr.LastModifiedUnix(), gr.LastModifiedUnixNs())
	}

	// PutObjectResponse: LastModifiedUnixNs.
	rawPut := NewPutObjectResponse(PutObjectResponseInput{
		Etag:               "def",
		Size:               5,
		LastModifiedUnix:   sec,
		LastModifiedUnixNs: ns,
	})
	pr, err := WrapPutObjectResponse(rawPut)
	if err != nil {
		t.Fatalf("WrapPutObjectResponse: %v", err)
	}
	if pr.LastModifiedUnix() != sec || pr.LastModifiedUnixNs() != ns {
		t.Fatalf("PutObjectResponse timestamps: sec=%d ns=%d", pr.LastModifiedUnix(), pr.LastModifiedUnixNs())
	}

	// StatObjectResponse: LastModifiedUnixNs.
	rawStat := NewStatObjectResponse(StatObjectResponseInput{
		Key:                "k",
		Etag:               "ghi",
		Size:               9,
		LastModifiedUnix:   sec,
		LastModifiedUnixNs: ns,
	})
	sr, err := WrapStatObjectResponse(rawStat)
	if err != nil {
		t.Fatalf("WrapStatObjectResponse: %v", err)
	}
	if sr.LastModifiedUnix() != sec || sr.LastModifiedUnixNs() != ns {
		t.Fatalf("StatObjectResponse timestamps: sec=%d ns=%d", sr.LastModifiedUnix(), sr.LastModifiedUnixNs())
	}

	// ListObjectsResponse / ObjectInfo: LastModifiedUnixNs.
	rawList := NewListObjectsResponse(ListObjectsResponseInput{
		Objects: []ObjectInfoInput{{
			Key:                "k",
			Etag:               "jkl",
			Size:               42,
			LastModifiedUnix:   sec,
			LastModifiedUnixNs: ns,
		}},
	})
	lr, err := WrapListObjectsResponse(rawList)
	if err != nil {
		t.Fatalf("WrapListObjectsResponse: %v", err)
	}
	ol := lr.Objects()
	if ol.Length() != 1 {
		t.Fatalf("Objects length = %d, want 1", ol.Length())
	}
	oi := ObjectInfoFromObject(ol.ObjectAt(0))
	if oi.LastModifiedUnix() != sec || oi.LastModifiedUnixNs() != ns {
		t.Fatalf("ObjectInfo timestamps: sec=%d ns=%d", oi.LastModifiedUnix(), oi.LastModifiedUnixNs())
	}

	// CompleteMultipartUploadResponse: LastModifiedUnixNs.
	rawCmu := NewCompleteMultipartUploadResponse(CompleteMultipartUploadResponseInput{
		Etag:               "mno-1",
		Size:               100,
		LastModifiedUnix:   sec,
		LastModifiedUnixNs: ns,
	})
	cr, err := WrapCompleteMultipartUploadResponse(rawCmu)
	if err != nil {
		t.Fatalf("WrapCompleteMultipartUploadResponse: %v", err)
	}
	if cr.LastModifiedUnix() != sec || cr.LastModifiedUnixNs() != ns {
		t.Fatalf("CompleteMultipartUploadResponse timestamps: sec=%d ns=%d", cr.LastModifiedUnix(), cr.LastModifiedUnixNs())
	}
}

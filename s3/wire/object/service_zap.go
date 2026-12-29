// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.
//
// HanzoS3Object service — full bucket, object, range, conditional CAS, listing,
// and multipart object storage over the canonical ZAP RPC envelope
// (zap-proto.io/go/rpc). Request/response payloads are zero-copy objectwire
// message buffers; per-RPC S3/IAM credentials travel in rpc.Call.Cap.

package objectwire

import (
	"context"
	"fmt"

	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
)

// MaxSinglePutBytes is the largest object payload a single PutObject ZAP frame
// carries, leaving headroom for metadata and RPC headers under transport's
// 64 MiB frame limit. Larger unconditional puts use multipart upload; larger
// conditional puts are refused with EntityTooLarge.
const MaxSinglePutBytes = 60 << 20

// Method ordinals for the HanzoS3Object service (stable 1-based wire ids).
const (
	// GetObject: GetObjectRequest -> GetObjectResponse.
	HanzoS3ObjectGetObjectOrdinal uint32 = 1
	// PutObject: PutObjectRequest -> PutObjectResponse.
	HanzoS3ObjectPutObjectOrdinal uint32 = 2
	// BucketExists: BucketExistsRequest -> BucketExistsResponse.
	HanzoS3ObjectBucketExistsOrdinal uint32 = 3
	// MakeBucket: MakeBucketRequest -> MakeBucketResponse.
	HanzoS3ObjectMakeBucketOrdinal uint32 = 4
	// ListBuckets: ListBucketsRequest -> ListBucketsResponse.
	HanzoS3ObjectListBucketsOrdinal uint32 = 5
	// RemoveBucket: RemoveBucketRequest -> RemoveBucketResponse.
	HanzoS3ObjectRemoveBucketOrdinal uint32 = 6
	// StatObject: StatObjectRequest -> StatObjectResponse.
	HanzoS3ObjectStatObjectOrdinal uint32 = 7
	// DeleteObject: DeleteObjectRequest -> DeleteObjectResponse.
	HanzoS3ObjectDeleteObjectOrdinal uint32 = 8
	// ListObjects: ListObjectsRequest -> ListObjectsResponse.
	HanzoS3ObjectListObjectsOrdinal uint32 = 9
	// CreateMultipartUpload: CreateMultipartUploadRequest -> CreateMultipartUploadResponse.
	HanzoS3ObjectCreateMultipartUploadOrdinal uint32 = 10
	// UploadPart: UploadPartRequest -> UploadPartResponse.
	HanzoS3ObjectUploadPartOrdinal uint32 = 11
	// CompleteMultipartUpload: CompleteMultipartUploadRequest -> CompleteMultipartUploadResponse.
	HanzoS3ObjectCompleteMultipartUploadOrdinal uint32 = 12
	// AbortMultipartUpload: AbortMultipartUploadRequest -> AbortMultipartUploadResponse.
	HanzoS3ObjectAbortMultipartUploadOrdinal uint32 = 13
	// ListParts: ListPartsRequest -> ListPartsResponse.
	HanzoS3ObjectListPartsOrdinal uint32 = 14
	// CompleteMultipartUploadIfAbsent uses the existing completion payloads.
	// A distinct ordinal prevents an old peer ignoring a new precondition field.
	HanzoS3ObjectCompleteMultipartUploadIfAbsentOrdinal uint32 = 15
)

// StatusError may be implemented by handler errors to specify the ZAP RPC
// status code returned in the response envelope (default: rpc.StatusInternal).
type StatusError interface {
	error
	RPCStatus() uint32
}

// RPCError is returned by HanzoS3ObjectClient when the server responds with a
// non-OK ZAP RPC status.
type RPCError struct {
	Method string
	Status uint32
	Body   string
}

func (e *RPCError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("HanzoS3Object.%s: %s", e.Method, e.Body)
	}
	return fmt.Sprintf("HanzoS3Object.%s: status %d", e.Method, e.Status)
}

// HanzoS3ObjectChannel ships one Call envelope and awaits its correlated
// Response. transport.Conn satisfies this.
type HanzoS3ObjectChannel interface {
	Call(envelope []byte) (rpc.Response, error)
	// NextPromiseID allocates a call's PromiseID from the CONNECTION rather than
	// from a per-client counter so concurrent clients sharing a pooled conn
	// never collide.
	NextPromiseID() uint32
}

// HanzoS3ObjectClient is a typed RPC client for the HanzoS3Object service over a
// ZAP call channel.
type HanzoS3ObjectClient struct {
	ch  HanzoS3ObjectChannel
	cap []byte
}

// NewHanzoS3ObjectClient returns a client that issues calls over ch, attaching
// capability (which may be nil) to every request.
func NewHanzoS3ObjectClient(ch HanzoS3ObjectChannel, capability []byte) *HanzoS3ObjectClient {
	return &HanzoS3ObjectClient{ch: ch, cap: capability}
}

// SetCapability updates the capability buffer attached to subsequent calls.
func (c *HanzoS3ObjectClient) SetCapability(capability []byte) {
	c.cap = capability
}

func (c *HanzoS3ObjectClient) invoke(method uint32, name string, target uint32, payload []byte) (rpc.Promise, []byte, error) {
	p := rpc.Promise{ID: c.ch.NextPromiseID()}
	call := rpc.Call{
		Method:    method,
		PromiseID: p.ID,
		Target:    target,
		Cap:       c.cap,
		Payload:   payload,
	}
	var (
		resp rpc.Response
		err  error
	)
	if dc, ok := c.ch.(interface {
		CallDirect(context.Context, rpc.Call) (rpc.Response, error)
	}); ok {
		resp, err = dc.CallDirect(context.Background(), call)
	} else if conn, ok := c.ch.(transport.Conn); ok {
		resp, err = transport.CallDirect(context.Background(), conn, call)
	} else {
		resp, err = c.ch.Call(rpc.BuildRequest(call))
	}
	if err != nil {
		return p, nil, err
	}
	if resp.Status != rpc.StatusOK {
		return p, nil, &RPCError{Method: name, Status: resp.Status, Body: string(resp.Body)}
	}
	return p, resp.Body, nil
}

func (c *HanzoS3ObjectClient) GetObject(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectGetObjectOrdinal, "GetObject", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) GetObjectOn(on rpc.Promise) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectGetObjectOrdinal, "GetObject", on.ID, nil)
}

func (c *HanzoS3ObjectClient) PutObject(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectPutObjectOrdinal, "PutObject", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) PutObjectOn(on rpc.Promise) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectPutObjectOrdinal, "PutObject", on.ID, nil)
}

func (c *HanzoS3ObjectClient) BucketExists(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectBucketExistsOrdinal, "BucketExists", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) MakeBucket(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectMakeBucketOrdinal, "MakeBucket", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) ListBuckets(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectListBucketsOrdinal, "ListBuckets", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) RemoveBucket(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectRemoveBucketOrdinal, "RemoveBucket", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) StatObject(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectStatObjectOrdinal, "StatObject", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) DeleteObject(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectDeleteObjectOrdinal, "DeleteObject", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) ListObjects(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectListObjectsOrdinal, "ListObjects", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) CreateMultipartUpload(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectCreateMultipartUploadOrdinal, "CreateMultipartUpload", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) UploadPart(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectUploadPartOrdinal, "UploadPart", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) CompleteMultipartUpload(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectCompleteMultipartUploadOrdinal, "CompleteMultipartUpload", rpc.NoTarget, req)
}

// CompleteMultipartUploadIfAbsent publishes the upload only if the key is absent.
// Never retry an unsupported method as ordinary completion.
func (c *HanzoS3ObjectClient) CompleteMultipartUploadIfAbsent(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectCompleteMultipartUploadIfAbsentOrdinal, "CompleteMultipartUploadIfAbsent", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) AbortMultipartUpload(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectAbortMultipartUploadOrdinal, "AbortMultipartUpload", rpc.NoTarget, req)
}

func (c *HanzoS3ObjectClient) ListParts(req []byte) (rpc.Promise, []byte, error) {
	return c.invoke(HanzoS3ObjectListPartsOrdinal, "ListParts", rpc.NoTarget, req)
}

// HanzoS3ObjectHandler is the server contract for the HanzoS3Object service.
// Each call receives the raw ZAP capability bytes (call.Cap, may be empty) and
// the zero-copy objectwire request payload, and returns an objectwire response
// payload.
type HanzoS3ObjectHandler interface {
	GetObject(cap, req []byte) ([]byte, error)
	PutObject(cap, req []byte) ([]byte, error)
	BucketExists(cap, req []byte) ([]byte, error)
	MakeBucket(cap, req []byte) ([]byte, error)
	ListBuckets(cap, req []byte) ([]byte, error)
	RemoveBucket(cap, req []byte) ([]byte, error)
	StatObject(cap, req []byte) ([]byte, error)
	DeleteObject(cap, req []byte) ([]byte, error)
	ListObjects(cap, req []byte) ([]byte, error)
	CreateMultipartUpload(cap, req []byte) ([]byte, error)
	UploadPart(cap, req []byte) ([]byte, error)
	CompleteMultipartUpload(cap, req []byte) ([]byte, error)
	AbortMultipartUpload(cap, req []byte) ([]byte, error)
	ListParts(cap, req []byte) ([]byte, error)
}

// HanzoS3ObjectCreateOnlyHandler is optional for existing handler implementations.
type HanzoS3ObjectCreateOnlyHandler interface {
	CompleteMultipartUploadIfAbsent(cap, req []byte) ([]byte, error)
}

func dispatchCall(h HanzoS3ObjectHandler, call rpc.Call) (uint32, []byte) {
	var (
		body []byte
		err  error
	)
	switch call.Method {
	case HanzoS3ObjectGetObjectOrdinal:
		body, err = h.GetObject(call.Cap, call.Payload)
	case HanzoS3ObjectPutObjectOrdinal:
		body, err = h.PutObject(call.Cap, call.Payload)
	case HanzoS3ObjectBucketExistsOrdinal:
		body, err = h.BucketExists(call.Cap, call.Payload)
	case HanzoS3ObjectMakeBucketOrdinal:
		body, err = h.MakeBucket(call.Cap, call.Payload)
	case HanzoS3ObjectListBucketsOrdinal:
		body, err = h.ListBuckets(call.Cap, call.Payload)
	case HanzoS3ObjectRemoveBucketOrdinal:
		body, err = h.RemoveBucket(call.Cap, call.Payload)
	case HanzoS3ObjectStatObjectOrdinal:
		body, err = h.StatObject(call.Cap, call.Payload)
	case HanzoS3ObjectDeleteObjectOrdinal:
		body, err = h.DeleteObject(call.Cap, call.Payload)
	case HanzoS3ObjectListObjectsOrdinal:
		body, err = h.ListObjects(call.Cap, call.Payload)
	case HanzoS3ObjectCreateMultipartUploadOrdinal:
		body, err = h.CreateMultipartUpload(call.Cap, call.Payload)
	case HanzoS3ObjectUploadPartOrdinal:
		body, err = h.UploadPart(call.Cap, call.Payload)
	case HanzoS3ObjectCompleteMultipartUploadOrdinal:
		body, err = h.CompleteMultipartUpload(call.Cap, call.Payload)
	case HanzoS3ObjectCompleteMultipartUploadIfAbsentOrdinal:
		creator, ok := h.(HanzoS3ObjectCreateOnlyHandler)
		if !ok {
			return rpc.StatusNotFound, nil
		}
		body, err = creator.CompleteMultipartUploadIfAbsent(call.Cap, call.Payload)
	case HanzoS3ObjectAbortMultipartUploadOrdinal:
		body, err = h.AbortMultipartUpload(call.Cap, call.Payload)
	case HanzoS3ObjectListPartsOrdinal:
		body, err = h.ListParts(call.Cap, call.Payload)
	default:
		return rpc.StatusNotFound, nil
	}
	if err != nil {
		status := uint32(rpc.StatusInternal)
		if se, ok := err.(StatusError); ok {
			status = se.RPCStatus()
		}
		return status, []byte(err.Error())
	}
	return rpc.StatusOK, body
}

// CallHandlerHanzoS3Object returns a zero-copy transport.CallHandler that
// dispatches directly to h without intermediate request/response envelope copies.
func CallHandlerHanzoS3Object(h HanzoS3ObjectHandler) transport.CallHandler {
	return func(call rpc.Call) (uint32, []byte) {
		return dispatchCall(h, call)
	}
}

// DispatchHanzoS3Object decodes a Call envelope, routes it by method ordinal to
// h, and returns the response envelope. An unknown ordinal yields StatusNotFound.
func DispatchHanzoS3Object(h HanzoS3ObjectHandler, envelope []byte) ([]byte, error) {
	call, err := rpc.ParseRequest(envelope)
	if err != nil {
		return nil, err
	}
	status, body := dispatchCall(h, call)
	return rpc.BuildResponse(status, call.PromiseID, body), nil
}

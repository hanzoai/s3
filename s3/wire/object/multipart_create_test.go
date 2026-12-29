// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package objectwire

import (
	"errors"
	"testing"

	"zap-proto.io/go/rpc"
)

// A legacy server only knows the original 14 methods. An unsupported
// conditional completion must never reach the unconditional handler.
type oldCompletionPeer struct {
	HanzoS3ObjectHandler
	calls  []uint32
	writes int
}

func (p *oldCompletionPeer) NextPromiseID() uint32 { return 1 }
func (p *oldCompletionPeer) Call(req []byte) (rpc.Response, error) {
	call, err := rpc.ParseRequest(req)
	if err != nil {
		return rpc.Response{}, err
	}
	p.calls = append(p.calls, call.Method)
	status, body := CallHandlerHanzoS3Object(p)(call)
	return rpc.Response{Status: status, Body: body}, nil
}
func (p *oldCompletionPeer) CompleteMultipartUpload(_, _ []byte) ([]byte, error) {
	p.writes++
	return NewCompleteMultipartUploadResponse(CompleteMultipartUploadResponseInput{}), nil
}

func TestMultipartCreateOnlyOldPeer(t *testing.T) {
	p := &oldCompletionPeer{}
	c := NewHanzoS3ObjectClient(p, nil)
	req := NewCompleteMultipartUploadRequest(CompleteMultipartUploadRequestInput{Bucket: "bucket", Key: "key", UploadId: "upload"})
	_, _, err := c.CompleteMultipartUploadIfAbsent(req)
	var unsupported *RPCError
	if !errors.As(err, &unsupported) || unsupported.Status != rpc.StatusNotFound || len(p.calls) != 1 || p.calls[0] != 15 || p.writes != 0 {
		t.Fatalf("calls %v writes %d error %v", p.calls, p.writes, err)
	}
	if _, _, err := c.CompleteMultipartUpload(req); err != nil || len(p.calls) != 2 || p.calls[1] != 12 || p.writes != 1 {
		t.Fatalf("legacy completion: calls %v writes %d error %v", p.calls, p.writes, err)
	}
}

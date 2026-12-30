// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package zapserver

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"

	zaplib "lux.network/zap"
)

// Native binary PQ ZAP wire message types (upper byte of ZAP Message Flags).
// Byte-identical to github.com/hanzoai/gateway/v2/edge/zapbridge.go and
// hanzoai/ingress/pkg/server/service/zap_native_pq.go.
const (
	MsgTypeOpRequest   uint16 = 0x82
	MsgTypeOpResponse  uint16 = 0x83
	MsgTypeStreamFrame uint16 = 0x84
)

// Edge decision flags carried natively in OpRequest.EdgeFlags / OpResponse.EdgeFlags.
const (
	EdgeFlagRateLimitCharged uint32 = 1 << 0
	EdgeFlagBillingDecided   uint32 = 1 << 1
	EdgeFlagStreaming        uint32 = 1 << 2
)

// StreamFrame flags for incremental chunked/SSE binary ZAP streaming.
const (
	StreamFlagData   uint32 = 1 << 0
	StreamFlagEnd    uint32 = 1 << 1
	StreamFlagCancel uint32 = 1 << 2
	StreamFlagSSE    uint32 = 1 << 3
	StreamFlagWSText uint32 = 1 << 4
	StreamFlagWSBin  uint32 = 1 << 5
)

// Canonical edge decision header names projected from OpRequest.EdgeFlags.
const (
	HeaderEdgeRateLimitCharged = "X-Edge-RateLimit-Charged"
	HeaderEdgeBillingDecided   = "X-Edge-Billing-Decided"
)

// DefaultMaxFrameSize bounds a single native binary ZAP frame (64 MiB).
const DefaultMaxFrameSize uint32 = 64 << 20

// Fixed aligned offsets for OpRequest in a lux.network/zap Object (64 bytes).
// Text/bytes slots are 8 bytes (relOffset uint32 + length uint32).
const (
	opReqIsAdmin     = 0  // bool   (1)
	opReqEdgeFlags   = 4  // uint32 (4)
	opReqPermissions = 8  // int64  (8)
	opReqOpID        = 16 // text   (8) -- "METHOD /path?query"
	opReqTenantID    = 24 // text   (8)
	opReqUserID      = 32 // text   (8)
	opReqStreamID    = 40 // text   (8)
	opReqHeaders     = 48 // bytes  (8) -- binary KV list
	opReqPayload     = 56 // bytes  (8) -- raw payload bytes
	opReqSlotSize    = 64
)

// Fixed aligned offsets for OpResponse in a lux.network/zap Object (24 bytes).
const (
	opRespStatus    = 0  // uint32 (4)
	opRespEdgeFlags = 4  // uint32 (4)
	opRespHeaders   = 8  // bytes  (8) -- binary KV list
	opRespPayload   = 16 // bytes  (8) -- raw payload bytes
	opRespSlotSize  = 24
)

// Fixed aligned offsets for StreamFrame in a lux.network/zap Object (32 bytes).
const (
	sfSeq      = 0  // uint64 (8)
	sfFlags    = 8  // uint32 (4)
	sfStreamID = 16 // text   (8)
	sfData     = 24 // bytes  (8)
	sfSlotSize = 32
)

// HeaderPair is a single binary-framed header key/value pair.
type HeaderPair struct {
	Key   string
	Value string
}

// OpRequest is the canonical zero-JSON typed binary ZAP operation request.
type OpRequest struct {
	OpID        string
	TenantID    string
	UserID      string
	IsAdmin     bool
	Permissions int64
	EdgeFlags   uint32
	StreamID    string
	Headers     []HeaderPair
	Payload     []byte
}

// OpResponse is the canonical zero-JSON typed binary ZAP operation response.
type OpResponse struct {
	Status    uint32
	EdgeFlags uint32
	Headers   []HeaderPair
	Payload   []byte
}

// StreamFrame is one incremental streaming chunk on a typed binary ZAP stream.
type StreamFrame struct {
	StreamID string
	Seq      uint64
	Flags    uint32
	Data     []byte
}

// EncodeHeadersBinary packs headers into a compact binary length-prefixed buffer
// ([uint16 count][uint16 klen][key][uint16 vlen][val]...), appending to dst with
// zero JSON serialization.
func EncodeHeadersBinary(dst []byte, pairs []HeaderPair) []byte {
	n := len(pairs)
	if n > 0xffff {
		n = 0xffff
	}
	dst = binary.LittleEndian.AppendUint16(dst, uint16(n))
	for i := 0; i < n; i++ {
		k, v := pairs[i].Key, pairs[i].Value
		if len(k) > 0xffff {
			k = k[:0xffff]
		}
		if len(v) > 0xffff {
			v = v[:0xffff]
		}
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(k)))
		dst = append(dst, k...)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(v)))
		dst = append(dst, v...)
	}
	return dst
}

// DecodeHeadersBinary unpacks a binary header buffer produced by EncodeHeadersBinary.
func DecodeHeadersBinary(src []byte) ([]HeaderPair, error) {
	if len(src) == 0 {
		return nil, nil
	}
	if len(src) < 2 {
		return nil, errors.New("zapserver: truncated binary headers count")
	}
	count := int(binary.LittleEndian.Uint16(src[:2]))
	off := 2
	out := make([]HeaderPair, 0, count)
	for i := 0; i < count; i++ {
		if off+2 > len(src) {
			return nil, errors.New("zapserver: truncated header key length")
		}
		kl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+kl+2 > len(src) {
			return nil, errors.New("zapserver: truncated header key")
		}
		k := string(src[off : off+kl])
		off += kl
		vl := int(binary.LittleEndian.Uint16(src[off : off+2]))
		off += 2
		if off+vl > len(src) {
			return nil, errors.New("zapserver: truncated header value")
		}
		v := string(src[off : off+vl])
		off += vl
		out = append(out, HeaderPair{Key: k, Value: v})
	}
	return out, nil
}

// BuildOpRequestBytes encodes req into raw lux.network/zap binary message bytes.
func BuildOpRequestBytes(req OpRequest) []byte {
	hdrBytes := EncodeHeadersBinary(make([]byte, 0, len(req.Headers)*32+2), req.Headers)
	b := zaplib.NewBuilder(opReqSlotSize + len(req.OpID) + len(req.TenantID) + len(req.UserID) + len(req.StreamID) + len(hdrBytes) + len(req.Payload) + 64)
	ob := b.StartObject(opReqSlotSize)
	ob.SetBool(opReqIsAdmin, req.IsAdmin)
	ob.SetUint32(opReqEdgeFlags, req.EdgeFlags)
	ob.SetInt64(opReqPermissions, req.Permissions)
	ob.SetText(opReqOpID, req.OpID)
	ob.SetText(opReqTenantID, req.TenantID)
	ob.SetText(opReqUserID, req.UserID)
	ob.SetText(opReqStreamID, req.StreamID)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opReqHeaders, hdrBytes)
	}
	if len(req.Payload) > 0 {
		ob.SetBytes(opReqPayload, req.Payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeOpRequest << 8)
}

// BuildOpRequest encodes req as a parsed *zaplib.Message.
func BuildOpRequest(req OpRequest) (*zaplib.Message, error) {
	return zaplib.Parse(BuildOpRequestBytes(req))
}

// ReadOpRequest decodes a zero-JSON OpRequest from a lux.network/zap Message.
func ReadOpRequest(msg *zaplib.Message) (OpRequest, error) {
	if msg == nil {
		return OpRequest{}, errors.New("zapserver: nil ZAP message")
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeOpRequest {
		return OpRequest{}, fmt.Errorf("zapserver: unexpected message type 0x%02x, want MsgTypeOpRequest (0x%02x)", mt, MsgTypeOpRequest)
	}
	root := msg.Root()
	hdrs, err := DecodeHeadersBinary(root.Bytes(opReqHeaders))
	if err != nil {
		return OpRequest{}, err
	}
	return OpRequest{
		IsAdmin:     root.Bool(opReqIsAdmin),
		EdgeFlags:   root.Uint32(opReqEdgeFlags),
		Permissions: root.Int64(opReqPermissions),
		OpID:        root.Text(opReqOpID),
		TenantID:    root.Text(opReqTenantID),
		UserID:      root.Text(opReqUserID),
		StreamID:    root.Text(opReqStreamID),
		Headers:     hdrs,
		Payload:     root.Bytes(opReqPayload),
	}, nil
}

// BuildOpResponseBytes encodes resp into raw lux.network/zap binary message bytes.
func BuildOpResponseBytes(resp OpResponse) []byte {
	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}
	hdrBytes := EncodeHeadersBinary(make([]byte, 0, len(resp.Headers)*32+2), resp.Headers)
	b := zaplib.NewBuilder(opRespSlotSize + len(hdrBytes) + len(resp.Payload) + 64)
	ob := b.StartObject(opRespSlotSize)
	ob.SetUint32(opRespStatus, status)
	ob.SetUint32(opRespEdgeFlags, resp.EdgeFlags)
	if len(hdrBytes) > 0 {
		ob.SetBytes(opRespHeaders, hdrBytes)
	}
	if len(resp.Payload) > 0 {
		ob.SetBytes(opRespPayload, resp.Payload)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeOpResponse << 8)
}

// BuildOpResponse encodes resp as a parsed *zaplib.Message.
func BuildOpResponse(resp OpResponse) (*zaplib.Message, error) {
	return zaplib.Parse(BuildOpResponseBytes(resp))
}

// ReadOpResponse decodes a zero-JSON OpResponse from a lux.network/zap Message.
func ReadOpResponse(msg *zaplib.Message) (OpResponse, error) {
	if msg == nil {
		return OpResponse{}, errors.New("zapserver: nil ZAP message")
	}
	if mt := msg.Flags() >> 8; mt != MsgTypeOpResponse {
		return OpResponse{}, fmt.Errorf("zapserver: unexpected message type 0x%02x, want MsgTypeOpResponse (0x%02x)", mt, MsgTypeOpResponse)
	}
	root := msg.Root()
	hdrs, err := DecodeHeadersBinary(root.Bytes(opRespHeaders))
	if err != nil {
		return OpResponse{}, err
	}
	return OpResponse{
		Status:    root.Uint32(opRespStatus),
		EdgeFlags: root.Uint32(opRespEdgeFlags),
		Headers:   hdrs,
		Payload:   root.Bytes(opRespPayload),
	}, nil
}

// BuildStreamFrameBytes encodes f into raw lux.network/zap binary message bytes.
func BuildStreamFrameBytes(f StreamFrame) []byte {
	b := zaplib.NewBuilder(sfSlotSize + len(f.StreamID) + len(f.Data) + 32)
	ob := b.StartObject(sfSlotSize)
	ob.SetUint64(sfSeq, f.Seq)
	ob.SetUint32(sfFlags, f.Flags)
	ob.SetText(sfStreamID, f.StreamID)
	if len(f.Data) > 0 {
		ob.SetBytes(sfData, f.Data)
	}
	ob.FinishAsRoot()
	return b.FinishWithFlags(MsgTypeStreamFrame << 8)
}

// BuildStreamFrame encodes f as a parsed *zaplib.Message.
func BuildStreamFrame(f StreamFrame) (*zaplib.Message, error) {
	return zaplib.Parse(BuildStreamFrameBytes(f))
}

// ReadStreamFrame decodes a zero-JSON StreamFrame from a lux.network/zap Message.
func ReadStreamFrame(msg *zaplib.Message) StreamFrame {
	root := msg.Root()
	return StreamFrame{
		Seq:      root.Uint64(sfSeq),
		Flags:    root.Uint32(sfFlags),
		StreamID: root.Text(sfStreamID),
		Data:     root.Bytes(sfData),
	}
}

// ReadFrameInto reads one [4-byte big-endian uint32 len][lux.network/zap bytes]
// frame from r into buf, reusing buf when capacity permits.
func ReadFrameInto(r *bufio.Reader, buf []byte, maxFrame uint32) ([]byte, error) {
	if maxFrame == 0 {
		maxFrame = DefaultMaxFrameSize
	}
	hdr, err := r.Peek(4)
	if err != nil {
		return buf, err
	}
	n := binary.BigEndian.Uint32(hdr)
	if _, err := r.Discard(4); err != nil {
		return buf, err
	}
	if n == 0 {
		return buf, errors.New("zapserver: zero-length frame")
	}
	if n > maxFrame {
		return buf, fmt.Errorf("zapserver: frame size %d exceeds max=%d", n, maxFrame)
	}
	if uint32(cap(buf)) < n {
		buf = make([]byte, n)
	} else {
		buf = buf[:n]
	}
	if _, err := io.ReadFull(r, buf); err != nil {
		return buf, err
	}
	return buf, nil
}

// WriteFrame writes [4-byte big-endian uint32 len][raw] to w in a single write,
// reusing wbuf when capacity permits.
func WriteFrame(w io.Writer, wbuf []byte, raw []byte) ([]byte, error) {
	if len(raw) == 0 || uint64(len(raw)) > uint64(DefaultMaxFrameSize) {
		return wbuf, fmt.Errorf("zapserver: invalid outgoing frame size %d", len(raw))
	}
	wbuf = wbuf[:0]
	wbuf = binary.BigEndian.AppendUint32(wbuf, uint32(len(raw)))
	wbuf = append(wbuf, raw...)
	_, err := w.Write(wbuf)
	return wbuf, err
}

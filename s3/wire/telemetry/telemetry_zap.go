// Copyright (C) 2026, Hanzo AI, Inc. All rights reserved.
// See the file LICENSE for licensing terms.
//
// Native Pure-PQ ZAP wire codec and RPC service for HanzoTelemetry.
// Zero protobuf, zero gRPC, zero HTTP — request and response payloads cross the
// wire as zero-copy ZAP objects over fail-closed Pure-PQ mTLS 1.3
// (TLS 1.3 + MLKEM1024 + FIPS 204 ML-DSA-65).

package telemetrywire

import (
	"crypto/tls"
	"errors"
	"fmt"

	zap "zap-proto.io/go"
	"zap-proto.io/go/rpc"
	"zap-proto.io/go/transport"
)

// Method ordinals for HanzoTelemetry (stable 1-based wire IDs).
const (
	HanzoTelemetryCollectOrdinal uint32 = 1
)

const (
	collectReqTopologyIDOff        = 0  // Text (8 bytes)
	collectReqVersionOff           = 8  // Text (8 bytes)
	collectReqOsOff                = 16 // Text (8 bytes)
	collectReqTotalDiskBytesOff    = 24 // Uint64 (8 bytes)
	collectReqTimestampOff         = 32 // Int64 (8 bytes)
	collectReqVolumeServerCountOff = 40 // Int32 (4 bytes)
	collectReqTotalVolumeCountOff  = 44 // Int32 (4 bytes)
	collectReqFilerCountOff        = 48 // Int32 (4 bytes)
	collectReqBrokerCountOff       = 52 // Int32 (4 bytes)
	collectReqSize                 = 56

	collectRespSuccessOff = 0 // Bool (1 byte, padded to 4)
	collectRespMessageOff = 4 // Text (8 bytes)
	collectRespSize       = 12
)

// CollectRequest is a zero-copy view into a ZAP-encoded telemetry payload.
type CollectRequest struct{ o zap.Object }

// WrapCollectRequest parses b and returns a zero-copy CollectRequest view.
func WrapCollectRequest(b []byte) (CollectRequest, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return CollectRequest{}, err
	}
	return CollectRequest{o: m.Root()}, nil
}

func (r CollectRequest) TopologyId() string       { return r.o.Text(collectReqTopologyIDOff) }
func (r CollectRequest) Version() string          { return r.o.Text(collectReqVersionOff) }
func (r CollectRequest) Os() string               { return r.o.Text(collectReqOsOff) }
func (r CollectRequest) TotalDiskBytes() uint64   { return r.o.Uint64(collectReqTotalDiskBytesOff) }
func (r CollectRequest) Timestamp() int64         { return r.o.Int64(collectReqTimestampOff) }
func (r CollectRequest) VolumeServerCount() int32 { return r.o.Int32(collectReqVolumeServerCountOff) }
func (r CollectRequest) TotalVolumeCount() int32  { return r.o.Int32(collectReqTotalVolumeCountOff) }
func (r CollectRequest) FilerCount() int32        { return r.o.Int32(collectReqFilerCountOff) }
func (r CollectRequest) BrokerCount() int32       { return r.o.Int32(collectReqBrokerCountOff) }

// CollectRequestInput holds field values for NewCollectRequest.
type CollectRequestInput struct {
	TopologyId        string
	Version           string
	Os                string
	VolumeServerCount int32
	TotalDiskBytes    uint64
	TotalVolumeCount  int32
	FilerCount        int32
	BrokerCount       int32
	Timestamp         int64
}

// NewCollectRequest encodes in as a ZAP CollectRequest message.
func NewCollectRequest(in CollectRequestInput) []byte {
	b := zap.NewBuilder(256)
	ob := b.StartObject(collectReqSize)
	ob.SetText(collectReqTopologyIDOff, in.TopologyId)
	ob.SetText(collectReqVersionOff, in.Version)
	ob.SetText(collectReqOsOff, in.Os)
	ob.SetUint64(collectReqTotalDiskBytesOff, in.TotalDiskBytes)
	ob.SetInt64(collectReqTimestampOff, in.Timestamp)
	ob.SetInt32(collectReqVolumeServerCountOff, in.VolumeServerCount)
	ob.SetInt32(collectReqTotalVolumeCountOff, in.TotalVolumeCount)
	ob.SetInt32(collectReqFilerCountOff, in.FilerCount)
	ob.SetInt32(collectReqBrokerCountOff, in.BrokerCount)
	ob.FinishAsRoot()
	return b.Finish()
}

// CollectResponse is a zero-copy view into a ZAP-encoded telemetry reply.
type CollectResponse struct{ o zap.Object }

// WrapCollectResponse parses b and returns a zero-copy CollectResponse view.
func WrapCollectResponse(b []byte) (CollectResponse, error) {
	m, err := zap.Parse(b)
	if err != nil {
		return CollectResponse{}, err
	}
	return CollectResponse{o: m.Root()}, nil
}

func (r CollectResponse) Success() bool   { return r.o.Bool(collectRespSuccessOff) }
func (r CollectResponse) Message() string { return r.o.Text(collectRespMessageOff) }

// CollectResponseInput holds field values for NewCollectResponse.
type CollectResponseInput struct {
	Success bool
	Message string
}

// NewCollectResponse encodes in as a ZAP CollectResponse message.
func NewCollectResponse(in CollectResponseInput) []byte {
	b := zap.NewBuilder(128)
	ob := b.StartObject(collectRespSize)
	ob.SetBool(collectRespSuccessOff, in.Success)
	ob.SetText(collectRespMessageOff, in.Message)
	ob.FinishAsRoot()
	return b.Finish()
}

// Collector is the server-side backend for HanzoTelemetry.
type Collector interface {
	Collect(req CollectRequest) (CollectResponseInput, error)
}

// Dispatch returns a ZAP transport.Dispatch handler bound to c.
func Dispatch(c Collector) transport.Dispatch {
	return func(envelope []byte) ([]byte, error) {
		call, err := rpc.ParseRequest(envelope)
		if err != nil {
			return nil, err
		}
		switch call.Method {
		case HanzoTelemetryCollectOrdinal:
			req, err := WrapCollectRequest(call.Payload)
			if err != nil {
				return rpc.BuildResponse(rpc.StatusInternal, call.PromiseID, []byte(err.Error())), nil
			}
			res, err := c.Collect(req)
			if err != nil {
				return rpc.BuildResponse(rpc.StatusInternal, call.PromiseID, []byte(err.Error())), nil
			}
			return rpc.BuildResponse(rpc.StatusOK, call.PromiseID, NewCollectResponse(res)), nil
		default:
			return rpc.BuildResponse(rpc.StatusNotFound, call.PromiseID, nil), nil
		}
	}
}

// ServePurePQ starts a fail-closed Pure-PQ mTLS 1.3 ZAP listener for
// HanzoTelemetry on network/addr. Nil or classical TLS configs are rejected
// with transport.ErrPurePQRequired.
func ServePurePQ(network, addr string, c Collector, tlsCfg *tls.Config) (*transport.Server, error) {
	if c == nil {
		return nil, errors.New("telemetrywire: nil collector")
	}
	if tlsCfg == nil {
		return nil, fmt.Errorf("%w: telemetry server TLS config required", transport.ErrPurePQRequired)
	}
	return transport.ListenPurePQ(network, addr, tlsCfg, Dispatch(c))
}

// Client is a typed ZAP client for HanzoTelemetry.
type Client struct {
	conn transport.Conn
}

// NewClient wraps an already-established transport.Conn.
func NewClient(conn transport.Conn) *Client {
	return &Client{conn: conn}
}

// DialPurePQ dials addr over fail-closed Pure-PQ mTLS 1.3 ZAP and verifies the
// negotiated PQ TLS state before returning a Client.
func DialPurePQ(network, addr string, tlsCfg *tls.Config) (*Client, error) {
	if tlsCfg == nil {
		return nil, fmt.Errorf("%w: telemetry client TLS config required", transport.ErrPurePQRequired)
	}
	conn, err := transport.DialPurePQ(network, addr, tlsCfg)
	if err != nil {
		return nil, err
	}
	if err := transport.VerifyPurePQTLSState(conn.TLS()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return NewClient(conn), nil
}

// Close closes the underlying ZAP transport connection.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Collect sends a telemetry snapshot over ZAP and returns the server reply.
func (c *Client) Collect(in CollectRequestInput) (CollectResponseInput, error) {
	if c == nil || c.conn == nil {
		return CollectResponseInput{}, errors.New("telemetrywire: nil client connection")
	}
	promiseID := c.conn.NextPromiseID()
	resp, err := c.conn.Call(rpc.BuildRequest(rpc.Call{
		Method:    HanzoTelemetryCollectOrdinal,
		PromiseID: promiseID,
		Target:    rpc.NoTarget,
		Payload:   NewCollectRequest(in),
	}))
	if err != nil {
		return CollectResponseInput{}, err
	}
	if resp.Status != rpc.StatusOK {
		if len(resp.Body) > 0 {
			return CollectResponseInput{}, fmt.Errorf("HanzoTelemetry.Collect: %s", resp.Body)
		}
		return CollectResponseInput{}, fmt.Errorf("HanzoTelemetry.Collect: status %d", resp.Status)
	}
	parsed, err := WrapCollectResponse(resp.Body)
	if err != nil {
		return CollectResponseInput{}, err
	}
	return CollectResponseInput{
		Success: parsed.Success(),
		Message: parsed.Message(),
	}, nil
}

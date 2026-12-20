package pb

// filer_zap_client.go re-exports the canonical ZAP-backed filer_pb.HanzoFilerClient
// for package-pb callers (WithFilerClient / WithGrpcFilerClient / the mount FUSE
// adapter). The bridge implementation lives in exactly ONE place —
// filer.NewZapFilerClient — which owns the per-RPC wire converters and the
// filerstream streaming adapters. This wrapper keeps the long-standing
// pb.NewZapFilerClient(conn) call shape (no capability token) without duplicating
// any conversion logic.

import (
	"zap-proto.io/go/transport"

	filer_pb "hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/svc/filer"
)

// NewZapFilerClient wraps an established transport.Conn as a
// filer_pb.HanzoFilerClient that routes every call over ZAP. It delegates to
// filer.NewZapFilerClient with no capability token; the caller owns conn's
// lifecycle.
func NewZapFilerClient(conn transport.Conn) filer_pb.HanzoFilerClient {
	return filer.NewZapFilerClient(conn, nil)
}

// NewVerifiedZapFilerClient verifies conn satisfies PQ ZAP requirements via
// VerifyZapConnPQ (transport.VerifyPQTLSState whenever TLS is active or
// RequirePQ() is true) before returning a filer_pb.HanzoFilerClient.
func NewVerifiedZapFilerClient(conn transport.Conn) (filer_pb.HanzoFilerClient, error) {
	if err := VerifyZapConnPQ(conn); err != nil {
		return nil, err
	}
	return NewZapFilerClient(conn), nil
}

package dash

import (
	"errors"
	"testing"

	"hanzo.ai/s3/s3/util"
	"zap-proto.io/go/transport"
)

// TestWorkerGrpcServer_StartWithTLS_FailClosedWithoutPQCerts proves the admin
// worker ZAP listener refuses to start without Pure-PQ mTLS 1.3 credentials.
func TestWorkerGrpcServer_StartWithTLS_FailClosedWithoutPQCerts(t *testing.T) {
	v := util.GetViper()
	prevCA, prevCert, prevKey := v.GetString("grpc.ca"), v.GetString("grpc.admin.cert"), v.GetString("grpc.admin.key")
	v.Set("grpc.ca", "")
	v.Set("grpc.admin.cert", "")
	v.Set("grpc.admin.key", "")
	t.Cleanup(func() {
		v.Set("grpc.ca", prevCA)
		v.Set("grpc.admin.cert", prevCert)
		v.Set("grpc.admin.key", prevKey)
	})

	srv := NewWorkerGrpcServer(&AdminServer{})
	err := srv.StartWithTLS(0)
	if err == nil {
		_ = srv.Stop()
		t.Fatal("expected StartWithTLS to fail closed without Pure-PQ certs, got nil")
	}
	if !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("StartWithTLS error = %v, want errors.Is(_, transport.ErrPurePQRequired)", err)
	}
}

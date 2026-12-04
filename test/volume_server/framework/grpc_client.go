package framework

import (
	"testing"

	"hanzo.ai/s3/s3/pb/volume_server_pb"
	"hanzo.ai/s3/s3/svc/volume"

	"zap-proto.io/go/transport"
)

// DialVolumeServer dials the volume server over the native ZAP transport (gRPC is
// gone) and returns the connection plus a volume_server_pb.VolumeServerClient
// backed by it (volume.New). The caller closes the returned conn.
func DialVolumeServer(t testing.TB, address string) (transport.Conn, volume_server_pb.VolumeServerClient) {
	t.Helper()

	conn, err := transport.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial volume ZAP %s: %v", address, err)
	}

	return conn, volume.New(conn, nil)
}

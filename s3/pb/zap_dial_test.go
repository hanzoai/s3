package pb

import (
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/spf13/viper"
	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/util"
)

// zapTestServer starts a Pure-PQ server whose streams read until they end, and
// returns its address and what a client needs to connect.
func zapTestServer(t testing.TB) (string, *tls.Config) {
	t.Helper()
	pki := generateTestMLDSA65PKI(t, DefaultPQTLSServerName)
	dir := stagePQBundleDir(t, pki)
	vp := &util.ViperProxy{Viper: viper.New()}
	srvCfg, err := mustPQServerTLSConfig(vp, "grpc.master", dir)
	if err != nil {
		t.Fatal(err)
	}
	cliCfg, err := mustPQClientTLSConfig(vp, "grpc.master", dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := transport.ListenStreamPurePQ("tcp", "127.0.0.1:0", srvCfg, nil, func(_ uint32, _ []byte, s transport.Stream) {
		for {
			if _, err := s.Recv(); err != nil {
				return
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv.Addr().String(), cliCfg
}

func TestDialPurePQCarriesStreams(t *testing.T) {
	addr, cfg := zapTestServer(t)
	conn, err := dialPurePQ(addr, cfg, zapPeerTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := VerifyZapConnPQ(conn); err != nil {
		t.Fatal(err)
	}
	st, err := conn.OpenStream(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := st.Send(make([]byte, 1<<20)); err != nil {
			t.Fatal(err)
		}
	}
	if conn.IsClosed() {
		t.Fatal("a healthy connection was closed")
	}
}

// A server that accepts and never answers must not hold its caller.
func TestDialPurePQGivesUpOnASilentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	start := time.Now()
	if conn, err := dialPurePQ(ln.Addr().String(), nil, zapPeerTimeout); err == nil {
		_ = conn.Close()
		t.Fatal("connected to a server that never answered")
	}
	if d := time.Since(start); d > zapDialTimeout+2*time.Second {
		t.Fatalf("gave up after %v, limit %v", d, zapDialTimeout)
	}
}

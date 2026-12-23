package s3server

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingListener counts the connections a lease server is asked for.
type countingListener struct {
	net.Listener
	opened atomic.Int64
	mu     sync.Mutex
	conns  []net.Conn
}

// hangUp closes every connection from the server's side.
func (l *countingListener) hangUp() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.opened.Add(1)
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

func BenchmarkHanzodStoreCommit(b *testing.B) {
	store, _ := reuseTestStore(b)
	key := "/hanzo/ha/s3/master/state"
	rev := int64(0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ok, rec, err := store.Commit(context.Background(), key, rev, QuasarMasterState{Epoch: 1, Writer: "s3-0", MaxFileID: uint64(i)})
		if err != nil || !ok {
			b.Fatalf("commit %d: ok=%v err=%v", i, ok, err)
		}
		rev = rec.ModRev
	}
}

func TestHanzodStore_KeepsItsConnection(t *testing.T) {
	store, ln := reuseTestStore(t)
	for i := 0; i < 50; i++ {
		if _, err := store.Load(context.Background(), "/hanzo/ha/s3/master/state"); err != nil {
			t.Fatal(err)
		}
	}
	if n := ln.opened.Load(); n != 1 {
		t.Fatalf("50 requests in a row opened %d connections, want 1", n)
	}
}

func TestHanzodStore_AsksAgainWhenTheServerHungUp(t *testing.T) {
	store, ln := reuseTestStore(t)
	key := "/hanzo/ha/s3/master/state"
	ok, rec, err := store.Commit(context.Background(), key, 0, QuasarMasterState{Epoch: 1, Writer: "s3-0", MaxFileID: 1})
	if err != nil || !ok {
		t.Fatalf("first commit: ok=%v err=%v", ok, err)
	}
	ln.hangUp()
	ok, rec, err = store.Commit(context.Background(), key, rec.ModRev, QuasarMasterState{Epoch: 1, Writer: "s3-0", MaxFileID: 2})
	if err != nil || !ok || rec.State.MaxFileID != 2 {
		t.Fatalf("commit after the server hung up: ok=%v rec=%+v err=%v", ok, rec, err)
	}
	if n := ln.opened.Load(); n != 2 {
		t.Fatalf("opened %d connections, want 2", n)
	}
}

func TestHanzodStore_ManyCallersKeepFewConnections(t *testing.T) {
	store, _ := reuseTestStore(t)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := store.Load(context.Background(), "/hanzo/ha/s3/master/state"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	kept := 0
	for _, list := range store.idle.conns {
		kept += len(list)
	}
	if kept == 0 || kept > s3ZapIdleMax {
		t.Fatalf("kept %d connections, want 1 to %d", kept, s3ZapIdleMax)
	}
	store.Close()
	if store.idle.take(normalizeS3ZAPEndpoint(store.endpoints[0])) != nil {
		t.Fatal("a closed store still hands out connections")
	}
}

func reuseTestStore(t testing.TB) (*HanzodStore, *countingListener) {
	t.Helper()
	pki := mintServerTestMLDSA65PKI(t, "hanzo-pq-zap.internal")
	base := func() *tls.Config {
		return &tls.Config{
			MinVersion:             tls.VersionTLS13,
			CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
			SessionTicketsDisabled: true,
		}
	}
	srv := base()
	srv.Certificates = []tls.Certificate{pki.serverCert}
	srv.ClientCAs = pki.caPool
	srv.ClientAuth = tls.RequireAndVerifyClientCert
	cli := base()
	cli.Certificates = []tls.Certificate{pki.clientCert}
	cli.RootCAs = pki.caPool
	cli.ServerName = "hanzo-pq-zap.internal"
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &countingListener{Listener: raw}
	serveTestS3PurePQZAP(tls.NewListener(ln, srv))
	t.Cleanup(func() { _ = ln.Close() })
	store, err := NewHanzodStore(HanzodStoreConfig{
		Endpoints:  []string{"zap+pq://" + raw.Addr().String()},
		Service:    "s3",
		TLSConfig:  cli,
		PurePQ:     true,
		RPCTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store, ln
}

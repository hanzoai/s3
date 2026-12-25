package s3server

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
)

// leaseServer is one address of a lease service. While frozen it still takes
// requests and acts on them, but none of its answers arrive.
type leaseServer struct {
	countingListener
	frozen atomic.Bool
}

func (s *leaseServer) Accept() (net.Conn, error) {
	c, err := s.countingListener.Accept()
	if err != nil {
		return nil, err
	}
	return &frozenConn{Conn: c, frozen: &s.frozen}, nil
}

type frozenConn struct {
	net.Conn
	frozen *atomic.Bool
}

func (c *frozenConn) Write(b []byte) (int, error) {
	if c.frozen.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// sharedListener serves several addresses from one set of records.
type sharedListener struct {
	net.Listener
	conns chan net.Conn
}

func (l *sharedListener) Accept() (net.Conn, error) {
	c, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

// Lease servers freeze and restart while a writer holds connections to them.
// As long as one answers, no write may be refused. When none does, every write
// must be. No file id may be handed out twice, lost answers included.
func TestQuasarCoordinator_LeaseServersFreezeAndRestart(t *testing.T) {
	const timeout = 400 * time.Millisecond
	pki := mintServerTestMLDSA65PKI(t, "hanzo-pq-zap.internal")
	srv := &tls.Config{
		MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		Certificates: []tls.Certificate{pki.serverCert}, ClientCAs: pki.caPool, ClientAuth: tls.RequireAndVerifyClientCert,
	}
	cli := &tls.Config{
		MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		Certificates: []tls.Certificate{pki.clientCert}, RootCAs: pki.caPool, ServerName: "hanzo-pq-zap.internal",
	}
	shared := &sharedListener{conns: make(chan net.Conn, 64)}
	var servers [2]*leaseServer
	var endpoints []string
	for i := range servers {
		raw, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s := &leaseServer{countingListener: countingListener{Listener: raw}}
		servers[i] = s
		endpoints = append(endpoints, "zap+pq://"+raw.Addr().String())
		t.Cleanup(func() { _ = raw.Close() })
		go func() {
			for {
				c, err := s.Accept()
				if err != nil {
					return
				}
				shared.conns <- tls.Server(c, srv)
			}
		}()
	}
	serveTestS3PurePQZAP(shared)

	store, err := NewHanzodStore(HanzodStoreConfig{
		Endpoints: endpoints, Service: "s3", TLSConfig: cli, PurePQ: true, RPCTimeout: timeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	topo := newQuasarTestTopology()
	c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo: topo, Self: "127.0.0.1:9333", Peers: []pb.ServerAddress{"127.0.0.1:9333"},
		Store: store, StateStore: store, LeaseTTL: 30 * time.Second, RenewInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	topo.Coordinator = c
	renew := func() error { _, err := c.Reconcile(context.Background()); return err }
	if err := renew(); err != nil || !c.IsWriter() {
		t.Fatalf("writer=%t err=%v", c.IsWriter(), err)
	}

	ids := given{seen: map[uint64]bool{}}
	// write runs eight writers and one renewal loop for d while then is applied
	// a third of the way in, and reports how many writes passed and failed.
	write := func(d time.Duration, then func()) (passed, refused int64) {
		var ok, no atomic.Int64
		var wg sync.WaitGroup
		end := time.Now().Add(d)
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for time.Now().Before(end) {
					id, err := c.NextFileId(1)
					if err != nil {
						no.Add(1)
						continue
					}
					ok.Add(1)
					ids.add(t, id)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				if err := renew(); err != nil {
					no.Add(1)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		time.Sleep(d / 3)
		then()
		wg.Wait()
		return ok.Load(), no.Load()
	}
	mustAllPass := func(what string, passed, refused int64) {
		t.Helper()
		t.Logf("%s: %d written, %d refused", what, passed, refused)
		if passed == 0 || refused != 0 {
			t.Errorf("%s: %d written and %d refused, want some and none", what, passed, refused)
		}
	}

	for i, s := range servers {
		p, r := write(1500*time.Millisecond, func() { s.frozen.Store(true) })
		mustAllPass([]string{"first server freezes", "second server freezes"}[i], p, r)
		s.hangUp()
		s.frozen.Store(false)
		p, r = write(600*time.Millisecond, s.hangUp)
		mustAllPass([]string{"first server restarts", "second server restarts"}[i], p, r)
	}

	for _, s := range servers {
		s.frozen.Store(true)
	}
	began := time.Now()
	if id, _, err := c.AllocateVolumeId(1); err == nil {
		t.Errorf("volume id %d was given while no lease server answered", id)
	}
	if took := time.Since(began); took > 3*timeout {
		t.Errorf("refusing took %v, want at most one timeout per server", took)
	}
	if err := renew(); !errors.Is(err, ErrQuasarQuorumLost) || !c.IsWriter() {
		t.Errorf("writer=%t err=%v, want the lease to stand without its servers", c.IsWriter(), err)
	}
	if id, err := c.NextFileId(1); err != nil {
		t.Errorf("a file id was refused while the lease stands: %v", err)
	} else {
		ids.add(t, id)
	}
	for _, s := range servers {
		s.hangUp()
		s.frozen.Store(false)
	}
	if err := renew(); err != nil || !c.IsWriter() {
		t.Fatalf("after the servers came back: writer=%t err=%v", c.IsWriter(), err)
	}
	p, r := write(300*time.Millisecond, func() {})
	mustAllPass("after both came back", p, r)
}

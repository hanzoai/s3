package s3server

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/sequence"
	"hanzo.ai/s3/s3/topology"
)

type fakeKeepConnectedStream struct {
	ctx     context.Context
	cancel  context.CancelFunc
	reqCh   chan *master_pb.KeepConnectedRequest
	respCh  chan *master_pb.KeepConnectedResponse
	closeMu sync.Mutex
	closed  bool
}

func newFakeKeepConnectedStream(initReq *master_pb.KeepConnectedRequest) *fakeKeepConnectedStream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeKeepConnectedStream{
		ctx:    ctx,
		cancel: cancel,
		reqCh:  make(chan *master_pb.KeepConnectedRequest, 2),
		respCh: make(chan *master_pb.KeepConnectedResponse, 64),
	}
	s.reqCh <- initReq
	return s
}

func (s *fakeKeepConnectedStream) Context() context.Context { return s.ctx }

func (s *fakeKeepConnectedStream) Send(resp *master_pb.KeepConnectedResponse) error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return io.EOF
	}
	s.respCh <- resp
	return nil
}

func (s *fakeKeepConnectedStream) Recv() (*master_pb.KeepConnectedRequest, error) {
	req, ok := <-s.reqCh
	if !ok {
		return nil, io.EOF
	}
	return req, nil
}

func (s *fakeKeepConnectedStream) Close() {
	s.closeMu.Lock()
	if !s.closed {
		s.closed = true
		s.cancel()
		close(s.reqCh)
	}
	s.closeMu.Unlock()
}

func newKeepConnectedTestMaster(t *testing.T) *MasterServer {
	t.Helper()
	topo := topology.NewTopology("test", sequence.NewMemorySequencer(), 1<<30, 5, false)
	ms := &MasterServer{
		option:           &MasterOption{Master: "127.0.0.1:9333"},
		Topo:             topo,
		Cluster:          cluster.NewCluster(),
		clientChans:      make(map[string]chan *master_pb.KeepConnectedResponse),
		coordinatorPeers: make(map[string]pb.ServerAddress),
	}
	ms.LockRingManager = cluster.NewLockRingManager(ms.broadcastToClients)
	if _, err := ms.RaftAddServer(context.Background(), &master_pb.RaftAddServerRequest{Id: "127.0.0.1:9333"}); err != nil {
		t.Fatalf("RaftAddServer: %v", err)
	}
	if !ms.Topo.IsWriter() {
		t.Fatal("expected test master to be writer")
	}
	return ms
}

// TestKeepConnected_ThreeFilerReconnectFullMeshSnapshot proves that when 3
// filers connect (or reconnect after a transient master disconnect) in any
// arbitrary order (s3-2 -> s3-0 -> s3-1, then s3-1 -> s3-2 -> s3-0), every
// filer receives add-node updates for BOTH peers — recovering all 6/6 directed
// replication edges without requiring pod restarts.
func TestKeepConnected_ThreeFilerReconnectFullMeshSnapshot(t *testing.T) {
	ms := newKeepConnectedTestMaster(t)

	runRound := func(label string, order []string) {
		t.Helper()
		type clientState struct {
			addr   string
			stream *fakeKeepConnectedStream
			done   chan error
			mu     sync.Mutex
			peers  map[string]bool
			sawSlf bool
		}

		clients := make(map[string]*clientState, len(order))
		var collectWg sync.WaitGroup

		for _, addr := range order {
			st := &clientState{
				addr: addr,
				stream: newFakeKeepConnectedStream(&master_pb.KeepConnectedRequest{
					ClientType:    cluster.FilerType,
					ClientAddress: addr,
					FilerGroup:    "default",
				}),
				done:  make(chan error, 1),
				peers: make(map[string]bool),
			}
			clients[addr] = st

			go func(c *clientState) {
				c.done <- ms.KeepConnected(c.stream)
			}(st)

			// Wait until this client has completed initial handshake (first response).
			firstResp := waitResp(t, st.stream.respCh, label+" handshake "+addr)
			recordClusterUpdate := func(c *clientState, resp *master_pb.KeepConnectedResponse) {
				u := resp.GetClusterNodeUpdate()
				if u == nil || u.NodeType != cluster.FilerType || u.FilerGroup != "default" {
					return
				}
				c.mu.Lock()
				if u.IsAdd {
					if u.Address == c.addr {
						c.sawSlf = true
					} else {
						c.peers[u.Address] = true
					}
				} else {
					delete(c.peers, u.Address)
				}
				c.mu.Unlock()
			}
			recordClusterUpdate(st, firstResp)

			collectWg.Add(1)
			go func(c *clientState) {
				defer collectWg.Done()
				for {
					select {
					case resp := <-c.stream.respCh:
						recordClusterUpdate(c, resp)
					case <-c.done:
						// Drain any remaining buffered responses.
						for {
							select {
							case resp := <-c.stream.respCh:
								recordClusterUpdate(c, resp)
							default:
								return
							}
						}
					}
				}
			}(st)
		}

		// Also connect a filer in a DIFFERENT group to prove group isolation.
		otherGroup := newFakeKeepConnectedStream(&master_pb.KeepConnectedRequest{
			ClientType:    cluster.FilerType,
			ClientAddress: "127.0.0.1:9999.19999",
			FilerGroup:    "other-group",
		})
		otherDone := make(chan error, 1)
		go func() { otherDone <- ms.KeepConnected(otherGroup) }()
		_ = waitResp(t, otherGroup.respCh, label+" other-group handshake")

		// Wait until all 3 filers observe BOTH peers (6/6 directed edges).
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			edges := 0
			for _, addr := range order {
				c := clients[addr]
				c.mu.Lock()
				edges += len(c.peers)
				c.mu.Unlock()
			}
			if edges == 6 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		totalEdges := 0
		for _, addr := range order {
			c := clients[addr]
			c.mu.Lock()
			got := make(map[string]bool, len(c.peers))
			for k, v := range c.peers {
				got[k] = v
			}
			c.mu.Unlock()
			if len(got) != 2 {
				t.Fatalf("%s: filer %s observed peers %v (count=%d), want 2 peers (full 6/6 mesh)", label, addr, got, len(got))
			}
			if got["127.0.0.1:9999.19999"] {
				t.Fatalf("%s: filer %s leaked peer from other-group", label, addr)
			}
			totalEdges += len(got)
		}
		if totalEdges != 6 {
			t.Fatalf("%s: total mesh edges = %d, want 6", label, totalEdges)
		}

		// Simulate transient master disconnect: drop all streams and wait for cleanup.
		otherGroup.Close()
		<-otherDone
		for _, addr := range order {
			clients[addr].stream.Close()
		}
		collectWg.Wait()
	}

	runRound("round1(s3-2->s3-0->s3-1)", []string{
		"127.0.0.1:8882.18882",
		"127.0.0.1:8880.18880",
		"127.0.0.1:8881.18881",
	})
	runRound("round2(s3-1->s3-2->s3-0)", []string{
		"127.0.0.1:8881.18881",
		"127.0.0.1:8882.18882",
		"127.0.0.1:8880.18880",
	})
}

func waitResp(t *testing.T, ch <-chan *master_pb.KeepConnectedResponse, label string) *master_pb.KeepConnectedResponse {
	t.Helper()
	select {
	case resp := <-ch:
		return resp
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for KeepConnected response (%s)", label)
		return nil
	}
}

package s3server

import (
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb/master_pb"
)

type nilGuardedKeepConnectedStream struct {
	*fakeKeepConnectedStream
	nilSends atomic.Int64
}

func (s *nilGuardedKeepConnectedStream) Send(resp *master_pb.KeepConnectedResponse) error {
	if resp == nil {
		s.nilSends.Add(1)
	}
	return s.fakeKeepConnectedStream.Send(resp)
}

// TestKeepConnected_ClosedMessageChanExitsCleanlyWithoutSendingNil guards
// against the production SIGSEGV where closing messageChan caused
// `case message := <-messageChan:` to pass nil into stream.Send(nil) ->
// KeepConnectedRespToWire(nil).
func TestKeepConnected_ClosedMessageChanExitsCleanlyWithoutSendingNil(t *testing.T) {
	ms := newKeepConnectedTestMaster(t)

	stream := &nilGuardedKeepConnectedStream{
		fakeKeepConnectedStream: newFakeKeepConnectedStream(&master_pb.KeepConnectedRequest{
			ClientType:    cluster.FilerType,
			ClientAddress: "127.0.0.1:18888",
			FilerGroup:    "default",
		}),
	}
	defer stream.Close()

	done := make(chan error, 1)
	go func() {
		done <- ms.KeepConnected(stream)
	}()

	// Wait for the initial handshake response so KeepConnected is in its main select loop.
	select {
	case resp := <-stream.respCh:
		if resp == nil {
			t.Fatal("received nil handshake response")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial KeepConnected response")
	}

	clientName := "default." + cluster.FilerType + "@127.0.0.1:18888"
	ms.clientChansLock.RLock()
	ch := ms.clientChans[clientName]
	ms.clientChansLock.RUnlock()
	if ch == nil {
		t.Fatalf("expected client channel %q to be registered", clientName)
	}

	// Close the client channel as happens when a client is removed or superseded.
	if !ms.deleteClient(clientName, ch) {
		t.Fatalf("expected deleteClient(%q) to close and remove active channel", clientName)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("KeepConnected returned error %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for KeepConnected to exit after messageChan close")
	}

	if got := stream.nilSends.Load(); got != 0 {
		t.Fatalf("stream.Send was called %d times with nil response, want 0", got)
	}
}

// TestKeepConnected_ReconnectSupersedesOldStreamWithoutCrashOrDroppingNewStream
// verifies the reconnect race where the same client identity opens a new
// KeepConnected stream before the old stream finishes tearing down: the old
// stream exits cleanly without sending nil, and its defer does not close the
// new stream's channel or evict the live filer from the lock ring.
func TestKeepConnected_ReconnectSupersedesOldStreamWithoutCrashOrDroppingNewStream(t *testing.T) {
	ms := newKeepConnectedTestMaster(t)
	const filerAddr = "127.0.0.1:18889"

	s1 := &nilGuardedKeepConnectedStream{
		fakeKeepConnectedStream: newFakeKeepConnectedStream(&master_pb.KeepConnectedRequest{
			ClientType:    cluster.FilerType,
			ClientAddress: filerAddr,
			FilerGroup:    "default",
		}),
	}
	defer s1.Close()

	done1 := make(chan error, 1)
	go func() { done1 <- ms.KeepConnected(s1) }()

	select {
	case <-s1.respCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for s1 handshake")
	}

	s2 := &nilGuardedKeepConnectedStream{
		fakeKeepConnectedStream: newFakeKeepConnectedStream(&master_pb.KeepConnectedRequest{
			ClientType:    cluster.FilerType,
			ClientAddress: filerAddr,
			FilerGroup:    "default",
		}),
	}
	defer s2.Close()

	done2 := make(chan error, 1)
	go func() { done2 <- ms.KeepConnected(s2) }()

	select {
	case <-s2.respCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for s2 handshake")
	}

	// Old stream must exit cleanly without sending nil.
	select {
	case err := <-done1:
		if err != nil {
			t.Fatalf("superseded stream s1 returned error %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for superseded stream s1 to exit")
	}
	if got := s1.nilSends.Load(); got != 0 {
		t.Fatalf("s1 received %d nil sends, want 0", got)
	}

	// Broadcast must still reach the active replacement stream s2.
	ms.broadcastToClients(&master_pb.KeepConnectedResponse{
		VolumeLocation: &master_pb.VolumeLocation{Url: "vol-reconnect-check:8080", NewVids: []uint32{42}},
	})

	deadline := time.After(3 * time.Second)
	sawBroadcast := false
	for !sawBroadcast {
		select {
		case resp := <-s2.respCh:
			if resp == nil {
				t.Fatal("s2 received nil response")
			}
			if vl := resp.GetVolumeLocation(); vl != nil && vl.GetUrl() == "vol-reconnect-check:8080" {
				sawBroadcast = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for broadcast on active replacement stream s2")
		}
	}

	// Live filer must still be present in the lock ring after s1's defer ran.
	servers := ms.LockRingManager.GetServers(cluster.FilerGroupName("default"))
	found := false
	for _, srv := range servers {
		if srv == filerAddr {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %q to remain in LockRingManager after superseded s1 exited; got %v", filerAddr, servers)
	}

	s2.Close()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("s2 returned error %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for s2 to exit")
	}
	if got := s2.nilSends.Load(); got != 0 {
		t.Fatalf("s2 received %d nil sends, want 0", got)
	}
}

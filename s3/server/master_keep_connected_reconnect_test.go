package s3server

import (
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
)

// TestMasterServerDeleteClientReconnectRace reproduces the live reconnect race
// where an old KeepConnected stream's deferred deleteClient ran after a new
// stream with the same clientName registered, closing the NEW stream's channel
// and causing KeepConnected to pass a nil message to stream.Send.
func TestMasterServerDeleteClientReconnectRace(t *testing.T) {
	ms := &MasterServer{
		clientChans: make(map[string]chan *master_pb.KeepConnectedResponse),
	}

	name1, ch1 := ms.addClient("hanzo-s3", "filer", pb.ServerAddress("s3-1:8888.18888"))
	name2, ch2 := ms.addClient("hanzo-s3", "filer", pb.ServerAddress("s3-1:8888.18888"))
	if name1 != name2 {
		t.Fatalf("expected identical clientName, got %q vs %q", name1, name2)
	}

	// Old connection exits and calls deleteClient with its own channel ch1.
	ms.deleteClient(name1, ch1)

	// ch1 must be closed so its drain goroutine exits.
	select {
	case _, ok := <-ch1:
		if ok {
			t.Fatalf("expected ch1 to be closed")
		}
	case <-time.After(time.Second):
		t.Fatalf("ch1 was not closed by deleteClient")
	}

	// ch2 must still be registered and open for broadcasts.
	msg := &master_pb.KeepConnectedResponse{
		VolumeLocation: &master_pb.VolumeLocation{Leader: "s3-2:9333"},
	}
	ms.broadcastToClients(msg)

	select {
	case got, ok := <-ch2:
		if !ok || got != msg {
			t.Fatalf("ch2 got (%v, ok=%v), want (%v, ok=true)", got, ok, msg)
		}
	case <-time.After(time.Second):
		t.Fatalf("ch2 did not receive broadcast after old client deleted")
	}

	// Deleting ch2 removes the map entry and closes ch2 cleanly.
	ms.deleteClient(name2, ch2)
	ms.clientChansLock.RLock()
	_, stillPresent := ms.clientChans[name2]
	ms.clientChansLock.RUnlock()
	if stillPresent {
		t.Fatalf("clientName still present in clientChans after deleting active channel")
	}
}

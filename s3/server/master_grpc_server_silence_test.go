package s3server

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"hanzo.ai/s3/s3/pb/master_pb"
)

// beatStream is the server's end of one heartbeat stream. Nothing arrives on it
// unless the test sends it.
type beatStream struct {
	beats chan *master_pb.Heartbeat
	ended chan error
}

func (s *beatStream) Send(*master_pb.HeartbeatResponse) error { return nil }
func (s *beatStream) Context() context.Context                { return context.Background() }
func (s *beatStream) Recv() (*master_pb.Heartbeat, error) {
	if heartbeat, ok := <-s.beats; ok {
		return heartbeat, nil
	}
	return nil, io.EOF
}

func fullBeat() *master_pb.Heartbeat {
	return &master_pb.Heartbeat{
		Ip:              "192.0.2.1",
		Port:            8080,
		LocationUuids:   []string{"disk"},
		MaxVolumeCounts: map[string]uint32{"": 8},
		Volumes:         []*master_pb.VolumeInformationMessage{{Id: 1, Version: 3}},
	}
}

func serveBeats(ms *MasterServer) *beatStream {
	s := &beatStream{beats: make(chan *master_pb.Heartbeat), ended: make(chan error, 1)}
	go func() { s.ended <- ms.SendHeartbeat(s) }()
	s.beats <- fullBeat()
	synctest.Wait()
	return s
}

func registered(ms *MasterServer) int { return len(ms.Topo.Lookup("", 1)) }

// close ends the stream as its peer would, so the server's reader returns.
func (s *beatStream) close() { close(s.beats); synctest.Wait() }

func TestSilentVolumeServerIsUnregistered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ms := newMembershipTestServer("127.0.0.1:100")
		s := serveBeats(ms)
		began := time.Now()

		if err := <-s.ended; err == nil {
			t.Fatal("a silent stream must end with an error")
		}
		if waited := time.Since(began); waited != 20*time.Second {
			t.Fatalf("stream ended after %v, want 20s", waited)
		}
		if n := registered(ms); n != 0 {
			t.Fatalf("%d locations left for the silent server's volume", n)
		}
		if _, known := ms.Topo.UuidMap["192.0.2.1:8080"]; known {
			t.Fatal("uuids of the silent server are still held")
		}
		s.close()
	})
}

func TestStalledVolumeServerStaysRegistered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ms := newMembershipTestServer("127.0.0.1:100")
		s := serveBeats(ms)

		// an 11 second stall on top of the 5 second pulse, again and again
		for range 5 {
			time.Sleep(16 * time.Second)
			s.beats <- &master_pb.Heartbeat{Ip: "192.0.2.1", Port: 8080}
			synctest.Wait()
		}
		select {
		case err := <-s.ended:
			t.Fatalf("stream of a stalling server ended: %v", err)
		default:
		}
		if n := registered(ms); n != 1 {
			t.Fatalf("locations = %d, want 1", n)
		}
		s.close()
	})
}

func TestVolumeServerReconnectsBeforeTheOldStreamEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ms := newMembershipTestServer("127.0.0.1:100")
		old := serveBeats(ms)
		time.Sleep(10 * time.Second)
		fresh := serveBeats(ms)

		// the old stream goes silent and times out; the new one keeps talking
		for range 3 {
			time.Sleep(5 * time.Second)
			fresh.beats <- &master_pb.Heartbeat{Ip: "192.0.2.1", Port: 8080}
			synctest.Wait()
		}
		if err := <-old.ended; err == nil {
			t.Fatal("old stream must have timed out")
		}
		if n := registered(ms); n != 1 {
			t.Fatalf("locations after the old stream ended = %d, want 1", n)
		}
		if _, known := ms.Topo.UuidMap["192.0.2.1:8080"]; !known {
			t.Fatal("uuids of the connected server were dropped")
		}
		old.close()

		fresh.close()
		<-fresh.ended
		if n := registered(ms); n != 0 {
			t.Fatalf("locations after the last stream ended = %d, want 0", n)
		}
	})
}

// A server that loads a directory another server holds is turned away, and
// turning it away leaves every registered server as it was.
func TestDuplicateDirectoryLeavesTheHolderRegistered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ms := newMembershipTestServer("127.0.0.1:100")
		holder := serveBeats(ms)

		other := &beatStream{beats: make(chan *master_pb.Heartbeat), ended: make(chan error, 1)}
		go func() { other.ended <- ms.SendHeartbeat(other) }()
		beat := fullBeat()
		beat.Ip = "192.0.2.2"
		other.beats <- beat
		if err := <-other.ended; err == nil {
			t.Fatal("duplicate directory must be refused")
		}
		other.close()

		if n := registered(ms); n != 1 {
			t.Fatalf("locations = %d, want 1", n)
		}
		holder.close()
		<-holder.ended
	})
}

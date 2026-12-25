package s3server

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/pb/rpc"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage"
	"hanzo.ai/s3/s3/storage/backend"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/types"
	masterzap "hanzo.ai/s3/s3/svc/master"
	"hanzo.ai/s3/s3/util"
)

// onWire is a heartbeat as the master receives it.
func onWire(t *testing.T, heartbeat *master_pb.Heartbeat) *master_pb.Heartbeat {
	t.Helper()
	received, err := masterzap.HeartbeatReqFromWire(masterzap.HeartbeatReqToWire(heartbeat))
	if err != nil {
		t.Error(err)
	}
	return received
}

// pipe joins a volume server's heartbeat stream to a master's handler. A muted
// pipe carries nothing, as from a process that is stopped.
type pipe struct {
	master_pb.HanzoClient
	t         *testing.T
	server    *beatStream
	responses chan *master_pb.HeartbeatResponse
	muted     atomic.Bool
	closed    sync.Once
}

type serverEnd struct {
	*beatStream
	p *pipe
}

func (e serverEnd) Send(response *master_pb.HeartbeatResponse) error {
	e.p.responses <- response
	return nil
}

func (p *pipe) SendHeartbeat(context.Context) (rpc.BidiStream[master_pb.Heartbeat, master_pb.HeartbeatResponse], error) {
	return p, nil
}

func (p *pipe) Send(heartbeat *master_pb.Heartbeat) error {
	if p.muted.Load() {
		return nil
	}
	select {
	case p.server.beats <- onWire(p.t, heartbeat):
		return nil
	case err := <-p.server.ended:
		p.server.ended <- err
		return io.EOF
	}
}

func (p *pipe) Recv() (*master_pb.HeartbeatResponse, error) {
	if response, ok := <-p.responses; ok {
		return response, nil
	}
	return nil, io.EOF
}

func (p *pipe) CloseSend() error {
	p.closed.Do(func() { close(p.server.beats); close(p.responses) })
	return nil
}

// held is a volume's data file whose Close waits, which keeps the volume's lock
// taken for as long as a disk would.
type held struct {
	backend.BackendStorageFile
	taken, release chan struct{}
}

func (h *held) Close() error {
	close(h.taken)
	<-h.release
	return nil
}

func TestServerWithOneStuckVolumeStaysRegistered(t *testing.T) {
	if testing.Short() {
		t.Skip("holds a volume's lock for 40 seconds")
	}
	store := storage.NewStore(pb.DialOption{}, "192.0.2.1", 8080, 18080, "192.0.2.1:8080", "server",
		[]string{t.TempDir()}, []int32{8}, []util.MinFreeSpace{{}}, "", storage.NeedleMapInMemory,
		[]types.DiskType{types.HardDriveType}, nil, 0, stats.DefaultDiskIOProbeConfig())
	defer store.Close()
	add := func(vid needle.VolumeId) {
		t.Helper()
		if err := store.AddVolume(vid, "", storage.NeedleMapInMemory, "000", "", 0, needle.GetCurrentVersion(), 0, types.HardDriveType, 3); err != nil {
			t.Fatal(err)
		}
	}
	add(1)
	add(2)
	// the first beat lists both volumes; no change is waiting to be told
	<-store.NewVolumesChan
	<-store.NewVolumesChan
	stuck := store.GetVolume(1)
	file := stuck.DataBackend
	lock := &held{BackendStorageFile: file, taken: make(chan struct{}), release: make(chan struct{})}
	stuck.DataBackend = lock

	ms := newMembershipTestServer("127.0.0.1:100")
	ms.option.VolumeSizeLimitMB = 100
	p := &pipe{t: t, server: &beatStream{beats: make(chan *master_pb.Heartbeat), ended: make(chan error, 1)},
		responses: make(chan *master_pb.HeartbeatResponse, 16)}
	go func() { p.server.ended <- ms.SendHeartbeat(serverEnd{p.server, p}) }()

	vs := &VolumeServer{store: store, pulsePeriod: 5 * time.Second, stopChan: make(chan bool)}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		vs.runHeartbeatStream(context.Background(), p, "127.0.0.1:100", vs.pulsePeriod, 0)
	}()
	defer func() {
		close(vs.stopChan)
		<-stopped
	}()

	listed := func(vid uint32) bool { return len(ms.Topo.Lookup("", needle.VolumeId(vid))) == 1 }
	within := func(limit time.Duration, what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(limit); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: not within %v", what, limit)
			}
		}
	}
	within(5*time.Second, "registration", func() bool { return listed(1) && listed(2) })

	go stuck.SwapDataBackend(file)
	<-lock.taken
	began := time.Now()
	released := false
	release := func() {
		if !released {
			released = true
			close(lock.release)
		}
	}
	defer release()

	// a mount queues behind nothing the collection holds
	time.Sleep(6 * time.Second)
	mounted := make(chan struct{})
	go func() { add(3); close(mounted) }()
	select {
	case <-mounted:
	case <-time.After(5 * time.Second):
		t.Fatal("a volume could not be added while another is stuck")
	}

	for time.Since(began) < 40*time.Second {
		if !listed(1) || !listed(2) {
			t.Fatalf("unregistered %v into the stall", time.Since(began))
		}
		wrote := make(chan error, 1)
		go func() {
			n := &needle.Needle{Id: types.NeedleId(time.Since(began)), Cookie: 1, Data: []byte("x")}
			_, err := store.WriteVolumeNeedle(2, n, true, false)
			wrote <- err
		}()
		select {
		case err := <-wrote:
			if err != nil {
				t.Fatalf("write to the other volume: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("the other volume is not writable")
		}
		time.Sleep(time.Second)
	}

	release()
	// what was held back during the stall arrives
	within(10*time.Second, "the added volume", func() bool { return listed(3) })

	p.muted.Store(true)
	silent := time.Now()
	within(volumeServerSilence+2*time.Second, "unregistering a stopped server", func() bool { return !listed(2) })
	if waited := time.Since(silent); waited < volumeServerSilence-6*time.Second {
		t.Fatalf("unregistered %v after the last beat", waited)
	}
}

// The beat sent while a collection runs is empty, so a master of any version
// takes nothing from it.
func TestEmptyHeartbeatChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ms := newMembershipTestServer("127.0.0.1:100")
		s := serveBeats(ms)
		full := fullBeat()
		full.DiskTags = []*master_pb.DiskTag{{DiskId: 0, Tags: []string{"fast"}}}
		full.EcShards = []*master_pb.VolumeEcShardInformationMessage{{Id: 9, EcIndexBits: 3, ShardSizes: []int64{1, 1}}}
		s.beats <- full
		s.beats <- &master_pb.Heartbeat{Ip: "192.0.2.1", Port: 8080, State: &volume_server_pb.VolumeServerState{Maintenance: true}}
		synctest.Wait()

		view := func() any {
			node := ms.Topo.ToTopologyInfo()
			return fmt.Sprintf("%s maintenance=%v", node.String(), ms.Topo.Lookup("", 1)[0].MaintenanceMode)
		}
		before := view()
		s.beats <- onWire(t, &master_pb.Heartbeat{})
		synctest.Wait()
		if after := view(); !reflect.DeepEqual(before, after) {
			t.Fatalf("topology changed:\n%v\n%v", before, after)
		}
		if n := registered(ms); n != 1 {
			t.Fatalf("locations = %d, want 1", n)
		}
		s.close()
		<-s.ended

		// nor does it register a server before its first full heartbeat
		fresh := &beatStream{beats: make(chan *master_pb.Heartbeat), ended: make(chan error, 1)}
		go func() { fresh.ended <- ms.SendHeartbeat(fresh) }()
		fresh.beats <- onWire(t, &master_pb.Heartbeat{})
		synctest.Wait()
		if n := len(ms.Topo.UuidMap); n != 0 {
			t.Fatalf("%d servers registered by an empty heartbeat", n)
		}
		fresh.close()
		<-fresh.ended
	})
}

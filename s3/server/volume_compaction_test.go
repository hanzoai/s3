package s3server

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/types"
	volumezap "hanzo.ai/s3/s3/svc/volume"
	"hanzo.ai/s3/s3/util"
	vsw "hanzo.ai/s3/s3/wire/volume_server"
	"zap-proto.io/go/transport"
)

// volumePKI configures what a volume server and its callers present.
func volumePKI(t *testing.T) {
	t.Helper()
	pki := mintServerTestMLDSA65PKI(t, "volume.hanzo.test")
	v := util.GetViper()
	for _, key := range []string{"grpc.ca", "grpc.volume.cert", "grpc.volume.key"} {
		was := v.GetString(key)
		t.Cleanup(func() { v.Set(key, was) })
	}
	v.Set("grpc.ca", pki.caPath)
	v.Set("grpc.volume.cert", pki.certPath)
	v.Set("grpc.volume.key", pki.keyPath)
}

type servedVolumeServer struct {
	vs      *VolumeServer
	address pb.ServerAddress
	port    int
}

// serveVolumes runs a volume server holding volumes 1 and 2, each with garbage,
// behind its real transport.
func serveVolumes(t *testing.T) *servedVolumeServer {
	t.Helper()
	store := storage.NewStore(pb.DialOption{}, "127.0.0.1", 1, 1, "127.0.0.1:1", "server",
		[]string{t.TempDir()}, []int32{8}, []util.MinFreeSpace{{}}, "", storage.NeedleMapInMemory,
		[]types.DiskType{types.HardDriveType}, nil, 0, stats.DefaultDiskIOProbeConfig())
	t.Cleanup(store.Close)
	for _, vid := range []needle.VolumeId{1, 2} {
		if err := store.AddVolume(vid, "", storage.NeedleMapInMemory, "001", "", 0, needle.GetCurrentVersion(), 0, types.HardDriveType, 3); err != nil {
			t.Fatal(err)
		}
		<-store.NewVolumesChan
		for id := uint64(1); id <= 20; id++ {
			n := &needle.Needle{Id: types.NeedleId(id), Cookie: 1, Data: make([]byte, 4096)}
			n.Checksum = needle.NewCRC(n.Data)
			if _, err := store.WriteVolumeNeedle(vid, n, true, false); err != nil {
				t.Fatal(err)
			}
			if id%2 == 0 {
				if _, err := store.DeleteVolumeNeedle(vid, n); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	vs := &VolumeServer{store: store}
	listener, _, err := pb.ListenStreamZap("127.0.0.1:0", "grpc.volume",
		vsw.Dispatch(volumezap.NewServerBackend(vs)), vsw.StreamHandler(volumezap.NewServerBackend(vs)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	return &servedVolumeServer{vs: vs, address: pb.NewServerAddress("127.0.0.1", 1, port), port: port}
}

func (s *servedVolumeServer) volume(vid needle.VolumeId) *storage.Volume {
	return s.vs.store.GetVolume(vid)
}

func (s *servedVolumeServer) compactedCopy(vid needle.VolumeId) bool {
	_, err := os.Stat(s.volume(vid).FileName(".cpd"))
	return err == nil
}

// intact reads every needle that was not deleted and writes one more.
func (s *servedVolumeServer) intact(t *testing.T, vid needle.VolumeId) {
	t.Helper()
	for id := uint64(1); id <= 20; id += 2 {
		if _, err := s.vs.store.ReadVolumeNeedle(vid, &needle.Needle{Id: types.NeedleId(id)}, nil, nil); err != nil {
			t.Fatalf("read %d of volume %d: %v", id, vid, err)
		}
	}
	n := &needle.Needle{Id: 100, Cookie: 1, Data: []byte("after")}
	n.Checksum = needle.NewCRC(n.Data)
	if _, err := s.vs.store.WriteVolumeNeedle(vid, n, true, false); err != nil {
		t.Fatalf("write to volume %d: %v", vid, err)
	}
}

// compact asks for a compaction as a master does.
func (s *servedVolumeServer) compact(ctx context.Context, vid uint32) error {
	return pb.WithVolumeServerClient(false, s.address, pb.DialOption{}, func(client volume_server_pb.VolumeServerClient) error {
		return operation.CompactVolume(ctx, client, &volume_server_pb.VacuumVolumeCompactRequest{VolumeId: vid},
			time.Minute, func(*volume_server_pb.VacuumVolumeCompactResponse) {})
	})
}

// masterOver is a master that knows volumes 1 and 2 on the servers given.
func masterOver(servers ...*servedVolumeServer) *MasterServer {
	ms := newMembershipTestServer("127.0.0.1:100")
	for i, s := range servers {
		rack := ms.Topo.GetOrCreateDataCenter("dc").GetOrCreateRack("rack")
		dn := rack.GetOrCreateDataNode("127.0.0.1", i+1, s.port, "", "", map[string]uint32{"": 8})
		var volumes []*master_pb.VolumeInformationMessage
		for _, vid := range []needle.VolumeId{1, 2} {
			_, message := s.volume(vid).ToVolumeInformationMessage()
			volumes = append(volumes, message)
		}
		ms.Topo.SyncDataNodeRegistration(volumes, dn)
	}
	return ms
}

func writable(ms *MasterServer, vid needle.VolumeId) bool {
	info := ms.Topo.ToInfo()
	for _, layout := range info.Layouts {
		for _, id := range layout.Writables {
			if id == vid {
				return true
			}
		}
	}
	return false
}

func vacuum(ms *MasterServer, vid uint32) {
	ms.Topo.Vacuum(pb.DialOption{}, 0.01, 1, vid, "", 0, false)
}

// A master that is refused, or whose commit fails on one replica, gives the
// volume back to writers at once.
func TestVolumeStaysWritableAfterAVacuumThatDidNot(t *testing.T) {
	volumePKI(t)
	first, second := serveVolumes(t), serveVolumes(t)
	ms := masterOver(first, second)
	if !writable(ms, 1) || !writable(ms, 2) {
		t.Fatalf("volumes must start writable: %+v", ms.Topo.ToInfo().Layouts)
	}
	revision := func(s *servedVolumeServer) uint16 { return s.volume(1).CompactionRevision }

	// one replica is busy with another volume
	first.vs.compactionPace = util.NewPace(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	busy := make(chan error, 1)
	go func() { busy <- first.compact(ctx, 2) }()
	for !first.compactedCopy(2) {
		time.Sleep(time.Millisecond)
	}
	if err := first.compact(context.Background(), 1); !errors.Is(err, volume_server_pb.ErrCompacting) {
		t.Fatalf("second compaction: %v", err)
	}
	if err := first.compact(context.Background(), 2); !errors.Is(err, volume_server_pb.ErrCompacting) {
		t.Fatalf("second compaction of the same volume: %v", err)
	}
	vacuum(ms, 1)
	if !writable(ms, 1) {
		t.Fatal("volume 1 is not writable after a refused compaction")
	}
	if revision(first) != 0 || revision(second) != 0 {
		t.Fatal("a volume was committed after one replica refused")
	}
	for began := time.Now(); second.compactedCopy(1); time.Sleep(time.Millisecond) {
		if time.Since(began) > 5*time.Second {
			t.Fatal("the other replica kept its copy")
		}
	}
	first.intact(t, 1)
	if !first.compactedCopy(2) {
		t.Fatal("the running compaction lost its copy")
	}

	// cancelled while it waits for its pace
	began := time.Now()
	cancel()
	if err := <-busy; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled compaction: %v", err)
	}
	for first.compactedCopy(2) {
		if time.Since(began) > 5*time.Second {
			t.Fatal("the volume server did not stop")
		}
		time.Sleep(time.Millisecond)
	}
	t.Logf("cancelled compaction stopped and removed its copy in %v", time.Since(began))
	first.vs.compactionPace = nil
	for errors.Is(first.compact(context.Background(), 2), volume_server_pb.ErrCompacting) {
		if time.Since(began) > 5*time.Second {
			t.Fatal("the volume server still refuses")
		}
		time.Sleep(time.Millisecond)
	}

	// the commit fails on one replica
	ms = masterOver(first, second)
	marker := second.volume(1).FileName(".cpc")
	if err := os.Mkdir(marker, 0o755); err != nil {
		t.Fatal(err)
	}
	vacuum(ms, 1)
	if revision(first) != 1 || revision(second) != 0 {
		t.Fatalf("revisions %d and %d, want the first replica committed and the second not", revision(first), revision(second))
	}
	if !writable(ms, 1) {
		t.Fatal("volume 1 is not writable after a failed commit")
	}
	first.intact(t, 1)
	second.intact(t, 1)

	// and the next vacuum takes up the replica that was left with its garbage
	if err := os.RemoveAll(marker); err != nil {
		t.Fatal(err)
	}
	vacuum(ms, 1)
	if revision(first) != 1 || revision(second) != 1 || !writable(ms, 1) {
		t.Fatalf("revisions %d and %d, writable %v", revision(first), revision(second), writable(ms, 1))
	}
	second.intact(t, 1)
}

// Peers on either side of the change still understand each other.
func TestCompactionBetweenOldAndNew(t *testing.T) {
	volumePKI(t)
	server := serveVolumes(t)

	// an older master half-closes at once and reads progress until the end
	conn, err := pb.DialZap(server.address.ToGrpcAddress(), "grpc.volume")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stream, err := conn.OpenStream(vsw.VolumeServerVacuumVolumeCompactOrdinal,
		vsw.NewVacuumVolumeCompactRequest(vsw.VacuumVolumeCompactRequestInput{VolumeID: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := stream.Recv(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if !server.compactedCopy(1) {
		t.Fatal("an older master's half-close stopped the compaction")
	}

	// an older volume server ignores the open stream, says nothing and ends it
	old, _, err := pb.ListenStreamZap("127.0.0.1:0", "grpc.volume",
		vsw.Dispatch(volumezap.NewServerBackend(server.vs)), func(uint32, []byte, transport.Stream) {})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	older := &servedVolumeServer{address: pb.NewServerAddress("127.0.0.1", 1, old.Addr().(*net.TCPAddr).Port)}
	if err := older.compact(context.Background(), 1); err != nil {
		t.Fatalf("an older server's end of stream: %v", err)
	}
}

// open starts a compaction stream as it is on the wire.
func (s *servedVolumeServer) open(t *testing.T, vid uint32) (transport.Conn, transport.Stream) {
	t.Helper()
	conn, err := pb.DialZap(s.address.ToGrpcAddress(), "grpc.volume")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	stream, err := conn.OpenStream(vsw.VolumeServerVacuumVolumeCompactOrdinal,
		vsw.NewVacuumVolumeCompactRequest(vsw.VacuumVolumeCompactRequestInput{VolumeID: vid}))
	if err != nil {
		t.Fatal(err)
	}
	return conn, stream
}

// An older master cannot tell a refusal from success, and goes on to commit.
func TestRefusedCompactionCannotBeCommitted(t *testing.T) {
	volumePKI(t)
	server := serveVolumes(t)
	server.vs.compactionPace = util.NewPace(1)
	conn, _ := server.open(t, 2)
	for !server.compactedCopy(2) {
		time.Sleep(time.Millisecond)
	}

	_, refused := server.open(t, 1)
	if err := refused.CloseSend(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := refused.Recv(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	for _, vid := range []needle.VolumeId{1, 2} {
		if _, _, err := server.vs.store.CommitCompactVolume(vid); err == nil {
			t.Fatalf("volume %d was committed", vid)
		}
		server.intact(t, vid)
	}

	// and a compaction whose master is gone stops
	conn.Close()
	for began := time.Now(); server.compactedCopy(2); time.Sleep(time.Millisecond) {
		if time.Since(began) > 5*time.Second {
			t.Fatal("the compaction of a master that is gone went on")
		}
	}
}

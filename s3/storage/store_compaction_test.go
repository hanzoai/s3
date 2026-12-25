package storage

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/types"
	"hanzo.ai/s3/s3/util"
)

// storeWithVolumes is a store holding volumes 1 and 2, ten needles each.
func storeWithVolumes(t *testing.T) *Store {
	t.Helper()
	s := NewStore(pb.DialOption{}, "192.0.2.1", 8080, 18080, "192.0.2.1:8080", "server",
		[]string{t.TempDir()}, []int32{8}, []util.MinFreeSpace{{}}, "", NeedleMapInMemory,
		[]types.DiskType{types.HardDriveType}, nil, 0, stats.DefaultDiskIOProbeConfig())
	t.Cleanup(s.Close)
	for _, vid := range []needle.VolumeId{1, 2} {
		if err := s.AddVolume(vid, "", NeedleMapInMemory, "000", "", 0, needle.GetCurrentVersion(), 0, types.HardDriveType, 3); err != nil {
			t.Fatal(err)
		}
		for id := uint64(1); id <= 10; id++ {
			if _, err := s.WriteVolumeNeedle(vid, newRandomNeedle(id), true, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func compactedCopy(v *Volume) int {
	n := 0
	for _, ext := range []string{".cpd", ".cpx"} {
		if util.FileExists(v.FileName(ext)) {
			n++
		}
	}
	return n
}

func TestStoreRunsOneCompactionAtATime(t *testing.T) {
	s := storeWithVolumes(t)
	first, second := s.GetVolume(1), s.GetVolume(2)

	// at one byte a second the first compaction waits on its pace for hours
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	running := make(chan error, 1)
	go func() { running <- s.CompactVolume(ctx, 1, 0, util.NewPace(1), nil) }()
	for !util.FileExists(first.FileName(".cpd")) {
		time.Sleep(time.Millisecond)
	}

	began := time.Now()
	for _, vid := range []needle.VolumeId{1, 2} {
		if err := s.CompactVolume(context.Background(), vid, 0, nil, nil); !errors.Is(err, volume_server_pb.ErrCompacting) {
			t.Fatalf("second compaction, of volume %d: %v", vid, err)
		}
	}
	if waited := time.Since(began); waited > time.Second {
		t.Fatalf("refused after %v", waited)
	}
	// what a master does next with a refused compaction must cost nothing
	if _, _, err := s.CommitCompactVolume(1); !errors.Is(err, volume_server_pb.ErrCompacting) {
		t.Fatalf("commit of the volume being compacted: %v", err)
	}
	if err := s.CommitCleanupVolume(1); !errors.Is(err, volume_server_pb.ErrCompacting) {
		t.Fatalf("cleanup of the volume being compacted: %v", err)
	}
	if !util.FileExists(first.FileName(".cpd")) {
		t.Fatal("the running compaction lost its copy")
	}
	if err := s.CommitCleanupVolume(2); err != nil {
		t.Fatalf("cleanup of another volume: %v", err)
	}
	if _, _, err := s.CommitCompactVolume(2); err == nil {
		t.Fatal("committed a volume that was never compacted")
	}
	if second.nm == nil || second.DataBackend == nil || util.FileExists(second.FileName(".cpc")) {
		t.Fatal("the refused commit touched the volume")
	}

	began = time.Now()
	cancel()
	select {
	case err := <-running:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled compaction: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a compaction waiting for its pace did not stop")
	}
	if n := compactedCopy(first); n != 0 {
		t.Fatalf("a cancelled compaction left %d files", n)
	}
	if err := s.CompactVolume(context.Background(), 2, 0, nil, nil); err != nil {
		t.Fatalf("compaction after a cancelled one: %v", err)
	}
}

// Whatever makes a commit fail while the old files are intact, the caller gets
// the error and the volume serves them again at once.
func TestFailedCommitKeepsTheVolume(t *testing.T) {
	obstruct := func(t *testing.T, path string) {
		t.Helper()
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, fail := range map[string]func(*testing.T, *Store, *Volume){
		"adding what arrived": func(t *testing.T, s *Store, v *Volume) {
			if _, err := s.WriteVolumeNeedle(1, newRandomNeedle(11), true, false); err != nil {
				t.Fatal(err)
			}
			obstruct(t, v.FileName(".cpd"))
		},
		"writing the marker": func(t *testing.T, _ *Store, v *Volume) { obstruct(t, v.FileName(".cpc")) },
		"the first rename":   func(t *testing.T, _ *Store, v *Volume) { obstruct(t, v.FileName(".cpd")) },
	} {
		t.Run(name, func(t *testing.T) {
			s := storeWithVolumes(t)
			v := s.GetVolume(1)
			// garbage, so that the compacted copy lays the needles out anew
			for id := uint64(2); id <= 10; id += 2 {
				if _, err := s.DeleteVolumeNeedle(1, &needle.Needle{Id: types.NeedleId(id), Cookie: 1}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.CompactVolume(context.Background(), 1, 0, nil, nil); err != nil {
				t.Fatal(err)
			}
			fail(t, s, v)
			if _, _, err := s.CommitCompactVolume(1); err == nil {
				t.Fatal("commit must report its failure")
			}
			if v.nm == nil || v.DataBackend == nil {
				t.Fatal("volume is left unloaded")
			}
			for id := uint64(1); id <= 10; id += 2 {
				if _, err := s.ReadVolumeNeedle(1, &needle.Needle{Id: types.NeedleId(id)}, nil, nil); err != nil {
					t.Fatalf("read %d: %v", id, err)
				}
			}
			if _, err := s.WriteVolumeNeedle(1, newRandomNeedle(12), true, false); err != nil {
				t.Fatalf("write after a failed commit: %v", err)
			}
			if n := compactedCopy(v); n != 0 || util.FileExists(v.FileName(".cpc")) {
				t.Fatalf("left %d compacted files, marker %v", n, util.FileExists(v.FileName(".cpc")))
			}
		})
	}
}

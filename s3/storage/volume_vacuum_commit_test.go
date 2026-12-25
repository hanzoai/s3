package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/super_block"
	"hanzo.ai/s3/s3/storage/types"
	"hanzo.ai/s3/s3/util"
)

const (
	beforeCompaction = 40
	duringCompaction = 3000
)

// compactedWithArrivals is a volume whose compacted copy is ready to commit,
// with thousands of needles and some deletes that arrived after the copy. It
// returns what each id must read as; nil means deleted.
func compactedWithArrivals(t *testing.T, dir string) (*Volume, map[uint64][]byte) {
	t.Helper()
	v, err := NewVolume(dir, dir, "", 1, NeedleMapInMemory, &super_block.ReplicaPlacement{}, &needle.TTL{}, 0, needle.GetCurrentVersion(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint64][]byte{}
	write := func(id uint64) {
		n := newRandomNeedle(id)
		if _, _, _, err := v.writeNeedle2(n, true, false); err != nil {
			t.Fatalf("write %d: %v", id, err)
		}
		want[id] = n.Data
	}
	remove := func(id uint64) {
		if _, err := v.deleteNeedle2(newEmptyNeedle(id)); err != nil {
			t.Fatalf("delete %d: %v", id, err)
		}
		want[id] = nil
	}
	for id := uint64(1); id <= beforeCompaction; id++ {
		write(id)
	}
	remove(1)
	if err := v.CompactByIndex(nil); err != nil {
		t.Fatal(err)
	}
	for id := uint64(beforeCompaction + 1); id <= beforeCompaction+duringCompaction; id++ {
		write(id)
	}
	remove(2)
	remove(beforeCompaction + 1)
	return v, want
}

// image is what a crash at this moment would leave: a copy of the files.
func image(t *testing.T, dir string) string {
	t.Helper()
	to := t.TempDir()
	if err := os.CopyFS(to, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	return to
}

// loadsAs loads a crash image and reads every needle back from it.
func loadsAs(t *testing.T, step, dir string, want map[uint64][]byte) {
	t.Helper()
	location := NewDiskLocation(dir, 10, util.MinFreeSpace{}, dir, "", nil, stats.DefaultDiskIOProbeConfig())
	defer location.Close()
	location.loadExistingVolumes(NeedleMapInMemory, 0)
	v, found := location.FindVolume(needle.VolumeId(1))
	if !found {
		t.Fatalf("%s: volume not loaded", step)
	}
	if v.IsReadOnly() {
		t.Fatalf("%s: volume is read-only", step)
	}
	for id, data := range want {
		n := &needle.Needle{Id: types.NeedleId(id)}
		_, err := v.readNeedle(n, nil, nil)
		if data == nil {
			if err == nil {
				t.Fatalf("%s: deleted needle %d is back", step, id)
			}
		} else if err != nil || !bytes.Equal(n.Data, data) {
			t.Fatalf("%s: needle %d: %v", step, id, err)
		}
	}
	for _, ext := range []string{".cpd", ".cpx", ".cpc"} {
		if _, err := os.Stat(filepath.Join(dir, "1"+ext)); !os.IsNotExist(err) {
			t.Fatalf("%s: %s is left", step, ext)
		}
	}
}

// Whatever moment of a commit a crash comes at, every needle that was confirmed
// reads back: until the marker is written the old files stand, and from then on
// the compacted ones do.
func TestCrashAtEveryStepOfACommit(t *testing.T) {
	dir := t.TempDir()
	v, want := compactedWithArrivals(t, dir)
	defer v.Close()
	name := func(dir, ext string) string { return filepath.Join(dir, "1"+ext) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	loadsAs(t, "copied", image(t, dir), want)

	must(v.makeupDiff(v.FileName(".cpd"), v.FileName(".cpx"), v.FileName(".dat"), v.FileName(".idx")))
	loadsAs(t, "arrivals added", image(t, dir), want)

	// the unsynced tail of either file may be lost before the marker
	for _, ext := range []string{".cpd", ".cpx"} {
		torn := image(t, dir)
		stat, err := os.Stat(name(torn, ext))
		must(err)
		must(os.Truncate(name(torn, ext), stat.Size()/2+1))
		loadsAs(t, "torn "+ext, torn, want)
	}

	must(v.writeCompactCommitMarker())
	loadsAs(t, "marker written", image(t, dir), want)

	must(os.Rename(name(dir, ".cpd"), name(dir, ".dat")))
	loadsAs(t, "data renamed", image(t, dir), want)

	must(os.Rename(name(dir, ".cpx"), name(dir, ".idx")))
	loadsAs(t, "index renamed", image(t, dir), want)
}

func TestCommitAfterThousandsOfArrivals(t *testing.T) {
	dir := t.TempDir()
	v, want := compactedWithArrivals(t, dir)
	began := time.Now()
	if err := v.CommitCompact(); err != nil {
		t.Fatal(err)
	}
	t.Logf("commit with %d needles to add: %v", duringCompaction+2, time.Since(began))
	v.Close()
	loadsAs(t, "committed", dir, want)
}

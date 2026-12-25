package storage

import (
	"os"
	"sync"
	"testing"
	"time"

	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/super_block"
	"hanzo.ai/s3/s3/util"
)

func paceTestVolume(t *testing.T, id needle.VolumeId, needles int) *Volume {
	t.Helper()
	dir := t.TempDir()
	v, err := NewVolume(dir, dir, "", id, NeedleMapInMemory, &super_block.ReplicaPlacement{}, &needle.TTL{}, 0, needle.GetCurrentVersion(), 0, 0)
	if err != nil {
		t.Fatalf("volume: %v", err)
	}
	t.Cleanup(v.Close)
	for i := range needles {
		n := newEmptyNeedle(uint64(i + 1))
		n.Data = make([]byte, 16<<10)
		n.Checksum = needle.NewCRC(n.Data)
		if _, _, _, err := v.writeNeedle2(n, true, false); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return v
}

// Volumes too small to be measured one by one stay at the pace together: the
// bytes they write take as long as the pace says, one after another or at once.
func TestSmallVolumesCompactAtOnePace(t *testing.T) {
	const rate = 1 << 20
	for _, atOnce := range []bool{false, true} {
		var volumes []*Volume
		for i := range 16 {
			volumes = append(volumes, paceTestVolume(t, needle.VolumeId(i+1), 8))
		}
		pace := util.NewPace(rate)
		start := time.Now()
		var wg sync.WaitGroup
		for _, v := range volumes {
			compact := func() {
				if err := v.CompactByIndex(&CompactOptions{Pace: pace}); err != nil {
					t.Error(err)
				}
			}
			if atOnce {
				wg.Go(compact)
			} else {
				compact()
			}
		}
		wg.Wait()
		took := time.Since(start)

		var written int64
		for _, v := range volumes {
			stat, err := os.Stat(v.FileName(".cpd"))
			if err != nil {
				t.Fatal(err)
			}
			written += stat.Size()
		}
		// the superblocks are not paced
		least := time.Duration(float64(written-16*super_block.SuperBlockSize)/rate*float64(time.Second)) - 20*time.Millisecond
		t.Logf("at once %v: %d bytes in %v, %.2f MiB/s", atOnce, written, took.Round(time.Millisecond), float64(written)/took.Seconds()/(1<<20))
		if took < least {
			t.Fatalf("at once %v: %d bytes in %v, the pace allows no less than %v", atOnce, written, took, least)
		}
	}
}

// The commit holds the volume's lock, so it charges the pace and does not wait.
func TestCommitChargesThePaceWithoutWaiting(t *testing.T) {
	v := paceTestVolume(t, 1, 4)
	if err := v.CompactByIndex(&CompactOptions{}); err != nil {
		t.Fatal(err)
	}
	late := newEmptyNeedle(100)
	late.Data = make([]byte, 64<<10)
	late.Checksum = needle.NewCRC(late.Data)
	if _, _, _, err := v.writeNeedle2(late, true, false); err != nil {
		t.Fatal(err)
	}
	v.lastCompactPace = util.NewPace(1 << 10) // the copy above would take a minute

	start := time.Now()
	if err := v.CommitCompact(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("commit took %v: it waited for the pace", took)
	}
	if due := v.lastCompactPace.Charge(1); due < 30*time.Second {
		t.Fatalf("the next writer waits %v, want the copied bytes charged", due)
	}
}

package storage

import (
	"os"
	"path/filepath"
	"testing"

	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage/types"
	"hanzo.ai/s3/s3/util"
)

// A disk whose free space cannot be read is not a full disk: the assessment
// and the growth rate stay as the last reading left them.
func TestFailedDiskReadingKeepsLastAssessment(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vol")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	loc := &DiskLocation{Directory: dir, IdxDirectory: dir, DiskType: types.HddType, MinFreeSpace: util.MinFreeSpace{Type: util.AsBytes, Bytes: 1, Raw: "1"}}
	config := stats.DefaultDiskIOProbeConfig()

	loc.CheckDiskSpace(config)
	tier, rate, space, readOnly := loc.PressureTier(), loc.growthTracker.Rate(), loc.AvailableSpace.Load(), loc.IsDiskSpaceEmergency()
	if space == 0 {
		t.Fatal("the test needs a disk with free space")
	}

	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= config.MaxStatFailures; i++ {
		loc.CheckDiskSpace(config)
	}
	if !loc.isDiskUnavailable.Load() {
		t.Fatal("a disk that no longer answers must be reported unavailable")
	}
	if got := loc.PressureTier(); got != tier {
		t.Errorf("tier %s, want %s", got, tier)
	}
	if got := loc.IsDiskSpaceEmergency(); got != readOnly {
		t.Errorf("read-only %v, want %v", got, readOnly)
	}
	if got := loc.AvailableSpace.Load(); got != space {
		t.Errorf("available space %d, want %d", got, space)
	}
	if got := loc.growthTracker.Rate(); got > rate {
		t.Errorf("growth rate %.0f B/s, want at most %.0f", got, rate)
	}
}

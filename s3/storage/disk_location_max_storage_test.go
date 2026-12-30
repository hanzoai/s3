package storage

import (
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

func TestDiskLocation_MaxStorageBytesRestrictsAndMarksReadOnly(t *testing.T) {
	dir := t.TempDir()
	loc := NewDiskLocation(dir, 100, util.MinFreeSpace{Type: util.AsPercent, Percent: 5, Raw: "5"}, "", types.HddType, nil, stats.DefaultDiskIOProbeConfig())
	t.Cleanup(loc.Close)

	rp, err := super_block.NewReplicaPlacementFromString("000")
	if err != nil {
		t.Fatalf("NewReplicaPlacementFromString: %v", err)
	}
	vol, err := NewVolume(dir, dir, "", needle.VolumeId(1), NeedleMapInMemory, rp, needle.EMPTY_TTL, 0, needle.GetCurrentVersion(), 0, 0)
	if err != nil {
		t.Fatalf("NewVolume: %v", err)
	}
	loc.SetVolume(vol.Id, vol)
	vol.location = loc

	// Write a 1 MiB payload to give the volume a measurable size.
	payload := make([]byte, 1<<20)
	n := &needle.Needle{Id: 1, Size: types.Size(len(payload)), Data: payload, DataSize: uint32(len(payload))}
	if _, _, _, err := vol.writeNeedle2(n, true, false); err != nil {
		t.Fatalf("writeNeedle2: %v", err)
	}

	used := loc.LocalStorageUsedBytes()
	if used < 1<<20 {
		t.Fatalf("LocalStorageUsedBytes = %d, want >= 1MiB", used)
	}

	now := time.Unix(1_700_000_000, 0)
	const plentyTotal uint64 = 4 << 40
	const plentyFree uint64 = 3 << 40

	// 1. Cap well above used (used*2): normal, writable, allocatable.
	loc.SetMaxStorageBytes(used * 2)
	a1 := loc.UpdateDiskPressure(plentyFree, plentyTotal, 75.0, now)
	if a1.RestrictNewAlloc || a1.ForceReadOnly || loc.IsDiskSpaceLow() || loc.IsDiskSpaceEmergency() || vol.IsReadOnly() {
		t.Fatalf("below 90%% of cap: expected normal writable state, got %+v (ro=%v)", a1, vol.IsReadOnly())
	}

	// 2. Used between 90% and 100% of cap: restricts new volume allocations while keeping existing volume writable.
	loc.SetMaxStorageBytes(used + used/20) // used ~= 95.2% of cap
	a2 := loc.UpdateDiskPressure(plentyFree, plentyTotal, 75.0, now.Add(time.Minute))
	if !a2.RestrictNewAlloc || a2.ForceReadOnly || !loc.IsDiskSpaceLow() || vol.IsReadOnly() {
		t.Fatalf("at ~95%% of cap: expected alloc_restricted=true read_only=false, got %+v (ro=%v)", a2, vol.IsReadOnly())
	}

	// 3. Used >= cap: marks volumes ReadOnly and restricts new allocations even when OS disk has 3 TiB free.
	loc.SetMaxStorageBytes(used)
	a3 := loc.UpdateDiskPressure(plentyFree, plentyTotal, 75.0, now.Add(2*time.Minute))
	if !a3.RestrictNewAlloc || !a3.ForceReadOnly || !loc.IsDiskSpaceLow() || !loc.IsDiskSpaceEmergency() || !vol.IsReadOnly() {
		t.Fatalf("at 100%% of cap: expected TierEmergency + ReadOnly=true, got %+v (ro=%v)", a3, vol.IsReadOnly())
	}

	// Verify heartbeat reports 0 free slots so master routes new volumes elsewhere.
	store := &Store{Locations: []*DiskLocation{loc}}
	hb := store.CollectHeartbeat()
	if got := hb.MaxVolumeCounts[string(types.HddType)]; got != 1 {
		t.Fatalf("CollectHeartbeat MaxVolumeCounts = %d, want 1 (usedSlots, zero free slots)", got)
	}

	// 4. Hysteresis: raising cap by 2% (used ~= 98%, above 95% recovery threshold) holds ReadOnly.
	loc.SetMaxStorageBytes(used + used/50)
	a4 := loc.UpdateDiskPressure(plentyFree, plentyTotal, 75.0, now.Add(3*time.Minute))
	if !a4.ForceReadOnly || !vol.IsReadOnly() {
		t.Fatalf("within 5%% recovery hysteresis: expected ReadOnly=true to hold, got %+v", a4)
	}

	// 5. Raising cap well above used clears ReadOnly and alloc restriction cleanly.
	loc.SetMaxStorageBytes(used * 3)
	a5 := loc.UpdateDiskPressure(plentyFree, plentyTotal, 75.0, now.Add(4*time.Minute))
	if a5.ForceReadOnly || a5.RestrictNewAlloc || vol.IsReadOnly() {
		t.Fatalf("well below cap: expected ReadOnly=false and RestrictNewAlloc=false, got %+v (ro=%v)", a5, vol.IsReadOnly())
	}

	// Verify CheckDiskSpace clamps AvailableSpace to cap budget.
	loc.SetMaxStorageBytes(used + 4096)
	loc.CheckDiskSpace(stats.DefaultDiskIOProbeConfig())
	if avail := loc.AvailableSpace.Load(); avail > 4096 {
		t.Fatalf("AvailableSpace = %d, want <= 4096 (clamped by MaxStorageBytes)", avail)
	}

	// Sanity check file exists on disk so test exercised real backend.
	if _, err := os.Stat(filepath.Join(dir, "1.dat")); err != nil {
		t.Fatalf("expected 1.dat: %v", err)
	}
}

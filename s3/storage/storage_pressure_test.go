package storage

import (
	"testing"
	"time"

	"hanzo.ai/s3/s3/storage/erasure_coding"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/super_block"
	"hanzo.ai/s3/s3/storage/types"
	"hanzo.ai/s3/s3/util"
)

func TestStoreAdaptivePressure85To99(t *testing.T) {
	dir := t.TempDir()
	loc := &DiskLocation{
		Directory:      dir,
		IdxDirectory:   dir,
		DiskType:       types.HddType,
		MaxVolumeCount: 16,
		MinFreeSpace:   util.MinFreeSpace{Type: util.AsPercent, Percent: 5, Raw: "5"},
	}
	loc.volumes = make(map[needle.VolumeId]*Volume)
	loc.ecVolumes = make(map[needle.VolumeId]*erasure_coding.EcVolume)

	rp, _ := super_block.NewReplicaPlacementFromString("000")
	vol, err := NewVolume(dir, dir, "", needle.VolumeId(91), NeedleMapInMemory, rp, &needle.TTL{}, 0, needle.GetCurrentVersion(), 0, 0)
	if err != nil {
		t.Fatalf("NewVolume: %v", err)
	}
	defer vol.Close()
	loc.SetVolume(needle.VolumeId(91), vol)

	store := &Store{Locations: []*DiskLocation{loc}}
	now := time.Unix(1_700_000_000, 0)
	total := uint64(4 << 40) // 4 TiB (DGX-scale disk)

	// Space steps 24h apart so steady-state EWMA growth rate stays < 3 MiB/s (TTE >> 2h),
	// exercising static utilization + reserve tiers cleanly before testing burst growth.
	checkStage := func(step int, usedPct float64, wantTier util.PressureTier, wantAlloc, wantExistingRO bool) {
		t.Helper()
		freePct := float32(100.0 - usedPct)
		freeBytes := uint64(float64(total) * float64(freePct) / 100.0)
		a := loc.UpdateDiskPressure(freeBytes, total, freePct, now.Add(time.Duration(step)*24*time.Hour))
		if a.Tier != wantTier {
			t.Fatalf("at %.1f%% used: got tier=%s want=%s (%s)", usedPct, a.Tier, wantTier, a.Description)
		}
		if gotAlloc := store.hasFreeDiskLocation(loc); gotAlloc != wantAlloc {
			t.Fatalf("at %.1f%% used: hasFreeDiskLocation=%v want=%v", usedPct, gotAlloc, wantAlloc)
		}
		if gotRO := vol.IsReadOnly(); gotRO != wantExistingRO {
			t.Fatalf("at %.1f%% used: vol.IsReadOnly=%v want=%v", usedPct, gotRO, wantExistingRO)
		}
	}

	// 85%: Monitor -> existing volumes writable, new allocations allowed
	checkStage(0, 85.0, util.TierMonitor, true, false)
	// 90%: Elevate -> existing volumes writable, new allocations allowed
	checkStage(1, 90.0, util.TierElevate, true, false)
	// 95%: Warning -> new allocations restricted, existing volumes STILL WRITABLE!
	checkStage(2, 95.0, util.TierWarning, false, false)
	// 97%: Critical -> new allocations restricted, existing volumes STILL WRITABLE (122.9 GiB > 20 GiB reserve)!
	checkStage(3, 97.0, util.TierCritical, false, false)
	// 99.1%: Emergency -> existing volumes protected read-only!
	checkStage(4, 99.1, util.TierEmergency, false, true)
	// Hysteresis: 98.5% stays Emergency; 96.5% restores writability of existing volumes!
	checkStage(5, 98.5, util.TierEmergency, false, true)
	checkStage(6, 96.5, util.TierCritical, false, false)
	// Recover to 90%: clears new allocation restriction too
	checkStage(7, 90.0, util.TierElevate, true, false)

	// Fast burst growth (drop from 10% free to 8% free in 10s => ~8 GiB/s, TTE ~40s):
	// growth-rate TTE guard escalates immediately to Emergency even at 92% used.
	burstTime := now.Add(7*24*time.Hour + 10*time.Second)
	burstFree := uint64(float64(total) * 0.08)
	burst := loc.UpdateDiskPressure(burstFree, total, 8.0, burstTime)
	if burst.Tier != util.TierEmergency || !vol.IsReadOnly() {
		t.Fatalf("expected rapid disk consumption burst to escalate to TierEmergency, got %s (%s)", burst.Tier, burst.Description)
	}
}

package topology

import (
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/sequence"
	"hanzo.ai/s3/s3/storage"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/super_block"
	"hanzo.ai/s3/s3/storage/types"
)

func newTestTopologyWithVolumes(t *testing.T, rpStr string) (*Topology, *DataNode, *DataNode, *super_block.ReplicaPlacement) {
	t.Helper()
	rp, err := super_block.NewReplicaPlacementFromString(rpStr)
	if err != nil {
		t.Fatalf("parse replica placement %q: %v", rpStr, err)
	}
	topo := NewTopology("test", sequence.NewMemorySequencer(), 30*1024*1024*1024, 5, false)
	dc := topo.GetOrCreateDataCenter("dc1")
	rack1 := dc.GetOrCreateRack("r1")
	rack2 := dc.GetOrCreateRack("r2")
	dn1 := rack1.GetOrCreateDataNode("127.0.0.1", 18080, 28080, "127.0.0.1:18080", "s3-0", map[string]uint32{"": 4000})
	dn2 := rack2.GetOrCreateDataNode("127.0.0.2", 18080, 28080, "127.0.0.2:18080", "s3-1", map[string]uint32{"": 4000})
	return topo, dn1, dn2, rp
}

func registerTestVolume(topo *Topology, dn *DataNode, vi storage.VolumeInfo) {
	dn.AddOrUpdateVolume(vi)
	topo.RegisterVolumeLayout(vi, dn)
}

// TestVacuumUnderReplicatedSkipsWithoutStallAndBacksOff verifies that automatic
// vacuum pre-filters under-replicated volumes before debiting per-server quota
// (avoiding the 10-second per-volume stall) and backs off unchanged volumes
// exponentially up to underReplicatedMaxBackoff.
func TestVacuumUnderReplicatedSkipsWithoutStallAndBacksOff(t *testing.T) {
	topo, dn1, _, rp := newTestTopologyWithVolumes(t, "010")

	// Register 200 under-replicated volumes (010 requires 2 copies, only dn1 has them).
	for vid := needle.VolumeId(1); vid <= 200; vid++ {
		registerTestVolume(topo, dn1, storage.VolumeInfo{
			Id:               vid,
			Size:             1024 * 1024,
			Collection:       "org-db",
			ReplicaPlacement: rp,
			Ttl:              needle.EMPTY_TTL,
			DeleteCount:      50,
			DeletedByteCount: 600 * 1024,
			DiskType:         types.HardDriveType.String(),
		})
	}

	start := time.Now()
	topo.Vacuum(pb.DialOption{}, 0.3, 1, 0, "", 0, true)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Vacuum on 200 under-replicated volumes stalled for %v (want <2s)", elapsed)
	}

	// Verify exponential backoff behavior directly on a single volume.
	vid := needle.VolumeId(999)
	t0 := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	if !topo.shouldSkipUnderReplicated(vid, 1, t0) {
		t.Fatalf("first observation must log")
	}
	if topo.shouldSkipUnderReplicated(vid, 1, t0.Add(30*time.Second)) {
		t.Fatalf("within 1m backoff window must suppress")
	}
	if !topo.shouldSkipUnderReplicated(vid, 1, t0.Add(underReplicatedInitialBackoff)) {
		t.Fatalf("at 1m expiry must log again and double backoff to 2m")
	}
	if topo.shouldSkipUnderReplicated(vid, 1, t0.Add(underReplicatedInitialBackoff+90*time.Second)) {
		t.Fatalf("within 2m backoff window must suppress")
	}
	// Changing replica count must immediately reset backoff.
	if !topo.shouldSkipUnderReplicated(vid, 0, t0.Add(underReplicatedInitialBackoff+90*time.Second)) {
		t.Fatalf("replica count change must reset backoff and log immediately")
	}
	// Recovery clears tracking state.
	topo.clearUnderReplicatedSkip(vid)
	if !topo.shouldSkipUnderReplicated(vid, 1, t0.Add(underReplicatedInitialBackoff+95*time.Second)) {
		t.Fatalf("after clearUnderReplicatedSkip, next observation must log immediately")
	}
}

// TestVacuumAutomaticPreFiltersCleanVolumes verifies that volumeNeedsVacuumCheck
// uses heartbeat-reported VolumeInfo to skip volumes strictly below
// garbageThreshold while still checking volumes at/above threshold or using the
// .sdx fallback (DeleteCount > 0 && DeletedByteCount == 0).
func TestVacuumAutomaticPreFiltersCleanVolumes(t *testing.T) {
	topo, dn1, dn2, rp := newTestTopologyWithVolumes(t, "010")

	addReplicaPair := func(vid needle.VolumeId, size uint64, delCount int, delBytes uint64) {
		vi := storage.VolumeInfo{
			Id:               vid,
			Size:             size,
			Collection:       "org-db",
			ReplicaPlacement: rp,
			Ttl:              needle.EMPTY_TTL,
			DeleteCount:      delCount,
			DeletedByteCount: delBytes,
			DiskType:         types.HardDriveType.String(),
		}
		registerTestVolume(topo, dn1, vi)
		registerTestVolume(topo, dn2, vi)
	}

	// Clean volumes (no deletes, or 10% < 30% threshold).
	addReplicaPair(1, 1000, 0, 0)
	addReplicaPair(2, 1000, 5, 100)
	// Eligible volumes (35% >= 30%, and .sdx fallback DeleteCount>0, DeletedByteCount==0).
	addReplicaPair(3, 1000, 5, 350)
	addReplicaPair(4, 1000, 5, 0)

	vl := topo.GetVolumeLayout("org-db", rp, needle.EMPTY_TTL, types.HardDriveType)
	locOf := func(vid needle.VolumeId) *VolumeLocationList {
		vl.accessLock.RLock()
		defer vl.accessLock.RUnlock()
		return vl.vid2location[vid].Copy()
	}

	if topo.volumeNeedsVacuumCheck(1, locOf(1), 0.3) {
		t.Fatalf("volume 1 (0 deletes) should be skipped")
	}
	if topo.volumeNeedsVacuumCheck(2, locOf(2), 0.3) {
		t.Fatalf("volume 2 (10%% garbage < 30%%) should be skipped")
	}
	if !topo.volumeNeedsVacuumCheck(3, locOf(3), 0.3) {
		t.Fatalf("volume 3 (35%% garbage >= 30%%) must be checked")
	}
	if !topo.volumeNeedsVacuumCheck(4, locOf(4), 0.3) {
		t.Fatalf("volume 4 (.sdx fallback DeleteCount>0, DeletedByteCount==0) must be checked")
	}
	// Explicit 0 threshold must always check.
	if !topo.volumeNeedsVacuumCheck(1, locOf(1), 0) {
		t.Fatalf("garbageThreshold=0 must always check")
	}

	// An automatic Vacuum sweep with only clean volumes must complete
	// immediately without making any network RPCs to the unreachable test addrs.
	cleanTopo, c1, c2, _ := newTestTopologyWithVolumes(t, "010")
	for vid := needle.VolumeId(1); vid <= 50; vid++ {
		vi := storage.VolumeInfo{
			Id:               vid,
			Size:             10000,
			Collection:       "clean",
			ReplicaPlacement: rp,
			Ttl:              needle.EMPTY_TTL,
			DeleteCount:      2,
			DeletedByteCount: 500, // 5% < 30%
			DiskType:         types.HardDriveType.String(),
		}
		registerTestVolume(cleanTopo, c1, vi)
		registerTestVolume(cleanTopo, c2, vi)
	}
	start := time.Now()
	cleanTopo.Vacuum(pb.DialOption{}, 0.3, 1, 0, "", 0, true)
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("automatic Vacuum on 50 clean volumes took %v (want instant skip)", elapsed)
	}
}

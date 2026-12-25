package topology

import (
	"sync"
	"testing"

	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/sequence"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/super_block"
	"hanzo.ai/s3/s3/storage/types"
)

func signedOn(topo *Topology, volumes int) *DataNode {
	rack := topo.GetOrCreateDataCenter("dc1").GetOrCreateRack("rack1")
	dn := rack.GetOrCreateDataNode("127.0.0.1", 34534, 0, "127.0.0.1", "", map[string]uint32{"": 25})
	var held []*master_pb.VolumeInformationMessage
	for id := 1; id <= volumes; id++ {
		held = append(held, &master_pb.VolumeInformationMessage{Id: uint32(id), Size: 1, Version: uint32(needle.GetCurrentVersion())})
	}
	topo.SyncDataNodeRegistration(held, dn)
	return dn
}

func layoutOf(topo *Topology) *VolumeLayout {
	rp, _ := super_block.NewReplicaPlacementFromByte(0)
	return topo.GetVolumeLayout("", rp, needle.EMPTY_TTL, types.HardDriveType)
}

// A layout may still list a server that has just been unlinked. The server
// then stands in no rack: a caller that asks for one is told there is no
// volume, and the master goes on.
func TestASignedOffServerMatchesNoPlace(t *testing.T) {
	topo := NewTopology("s3fs", sequence.NewMemorySequencer(), 32*1024, 5, false)
	dn := signedOn(topo, 3)
	vl := layoutOf(topo)
	inRack := &VolumeGrowOption{DataCenter: "dc1", Rack: "rack1"}
	if _, _, _, _, err := vl.PickForWrite(1, inRack); err != nil {
		t.Fatalf("a server that is signed on: %v", err)
	}
	dn.Parent().UnlinkChildNode(dn.Id())
	for _, option := range []*VolumeGrowOption{{Rack: "rack1"}, {DataCenter: "dc1"}, inRack} {
		if vid, _, _, grow, err := vl.PickForWrite(1, option); err == nil || !grow {
			t.Fatalf("%+v: picked volume %d on a server that has signed off (grow %v)", option, vid, grow)
		}
	}
	writables := vl.CloneWritableVolumes()
	if !vl.ShouldGrowVolumesByDcAndRack(&writables, "dc1", "rack1") {
		t.Fatal("a server that has signed off counts as room in the rack")
	}
	if id := dn.GetDataCenterId() + dn.GetRackId(); id != "" {
		t.Fatalf("a server that has signed off stands in %q", id)
	}
}

// Placing goes on while a server signs off and on again.
func TestPlacingWhileAServerSignsOffAndOn(t *testing.T) {
	topo := NewTopology("s3fs", sequence.NewMemorySequencer(), 32*1024, 5, false)
	signedOn(topo, 5)
	vl, stop := layoutOf(topo), make(chan struct{})
	var placing sync.WaitGroup
	for range 4 {
		placing.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					vl.PickForWrite(1, &VolumeGrowOption{DataCenter: "dc1", Rack: "rack1"})
					for _, dn := range vl.ListVolumeServers() {
						_ = dn.GetDataCenterId() + dn.GetRackId()
					}
				}
			}
		})
	}
	for range 2000 {
		dn := signedOn(topo, 5)
		topo.UnRegisterDataNode(dn)
	}
	close(stop)
	placing.Wait()
	signedOn(topo, 5)
	if _, _, _, _, err := vl.PickForWrite(1, &VolumeGrowOption{Rack: "rack1"}); err != nil {
		t.Fatalf("after the server signed on again: %v", err)
	}
}

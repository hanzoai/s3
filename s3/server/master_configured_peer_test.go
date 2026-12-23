package s3server

import (
	"slices"
	"testing"
	"time"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
)

// A master named by -peers that goes down must stay a candidate: when it comes
// back, nothing may announce it to this master. One that joined by itself is
// still forgotten once it is gone.
func TestConfiguredMasterStaysACandidateWhileDown(t *testing.T) {
	const configured, joined = "127.0.0.1:1", "127.0.0.1:2" // nothing listens on either
	ms := newKeepConnectedTestMaster(t)
	ms.coordinatorPeers[configured] = configured
	ms.configuredPeers = []pb.ServerAddress{configured}

	leave := func(addr string) {
		ms.OnPeerUpdate(&master_pb.ClusterNodeUpdate{NodeType: cluster.MasterType, Address: addr}, time.Now())
	}
	ms.OnPeerUpdate(&master_pb.ClusterNodeUpdate{NodeType: cluster.MasterType, Address: joined, IsAdd: true}, time.Now())
	leave(configured)
	leave(joined)

	if _, ok := ms.coordinatorPeers[configured]; !ok {
		t.Error("configured master was forgotten while down")
	}
	if _, ok := ms.coordinatorPeers[joined]; ok {
		t.Error("self-joined master was kept after it left")
	}
	if slices.Contains(ms.Topo.Coordinator.Members(), pb.ServerAddress(configured)) {
		t.Error("a master that is down is listed as live")
	}
}

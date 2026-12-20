package s3server

import (
	"net/http"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/storage/needle"
)

// ClusterStatusResult is the JSON shape served at /cluster/status. It replaces
// the raft StatusHandler: there is no leader, so it reports the pinned writer.
type ClusterStatusResult struct {
	IsWriter        bool               `json:"IsWriter,omitempty"`
	Writer          pb.ServerAddress   `json:"Writer,omitempty"`
	Members         []pb.ServerAddress `json:"Members,omitempty"`
	MaxVolumeId     needle.VolumeId    `json:"MaxVolumeId,omitempty"`
	CoordinatorMode string             `json:"CoordinatorMode,omitempty"`
	FencingEpoch    uint64             `json:"FencingEpoch,omitempty"`
}

func (ms *MasterServer) ClusterStatusHandler(w http.ResponseWriter, r *http.Request) {
	ret := ClusterStatusResult{
		IsWriter:    ms.Topo.IsWriter(),
		MaxVolumeId: ms.Topo.GetMaxVolumeId(),
	}
	if ms.Topo.Coordinator != nil {
		ret.Writer = ms.Topo.Coordinator.Writer()
		ret.Members = ms.Topo.Coordinator.Members()
		if m, ok := ms.Topo.Coordinator.(interface{ CoordinatorMode() string }); ok {
			ret.CoordinatorMode = m.CoordinatorMode()
		}
		if e, ok := ms.Topo.Coordinator.(interface{ FencingEpoch() uint64 }); ok {
			ret.FencingEpoch = e.FencingEpoch()
		}
	}
	writeJsonQuiet(w, r, http.StatusOK, ret)
}

// ClusterHealthzHandler is the writer's readiness probe: it reports Locked when
// the writer is holding an admin lock, mirroring the old raft HealthzHandler.
func (ms *MasterServer) ClusterHealthzHandler(w http.ResponseWriter, r *http.Request) {
	if ms.Topo.IsWriter() {
		isLocked, err := ms.Topo.IsChildLocked()
		if err != nil {
			glog.Errorf("ClusterHealthzHandler: %+v", err)
		}
		if isLocked {
			w.WriteHeader(http.StatusLocked)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// ClusterWriterHandler is the strict writer-authority probe for hanzod
// LeaseCoordinator (`HANZO_HA_S3_HEALTH_URL=http://127.0.0.1:9333/cluster/writer`):
// returns 200 OK only when this master is the active fenced writer (and unlocked),
// 423 Locked when admin-locked, and 503 Service Unavailable on standbys.
func (ms *MasterServer) ClusterWriterHandler(w http.ResponseWriter, r *http.Request) {
	if !ms.Topo.IsWriter() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	isLocked, err := ms.Topo.IsChildLocked()
	if err != nil {
		glog.Errorf("ClusterWriterHandler: %+v", err)
	}
	if isLocked {
		w.WriteHeader(http.StatusLocked)
		return
	}
	w.WriteHeader(http.StatusOK)
}

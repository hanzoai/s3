package s3server

import (
	"context"
	"strconv"
	"time"

	"hanzo.ai/s3/s3/stats"

	"runtime"

	"github.com/prometheus/procfs"
	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
	"hanzo.ai/s3/s3/storage/needle"
)

var numCPU = runtime.NumCPU()

func (vs *VolumeServer) VacuumVolumeCheck(ctx context.Context, req *volume_server_pb.VacuumVolumeCheckRequest) (*volume_server_pb.VacuumVolumeCheckResponse, error) {

	resp := &volume_server_pb.VacuumVolumeCheckResponse{}

	garbageRatio, err := vs.store.CheckCompactVolume(needle.VolumeId(req.VolumeId))

	resp.GarbageRatio = garbageRatio

	if err != nil {
		glog.V(3).Infof("check volume %d: %v", req.VolumeId, err)
	}

	return resp, err

}

// compactReportBytes is how much a compaction copies between two reports.
const compactReportBytes = 128 << 20

func (vs *VolumeServer) VacuumVolumeCompact(req *volume_server_pb.VacuumVolumeCompactRequest, stream volume_server_pb.VolumeServer_VacuumVolumeCompactServer) error {
	if err := vs.checkGrpcAdminAuth(stream.Context()); err != nil {
		return err
	}
	if err := vs.CheckMaintenanceMode(); err != nil {
		return err
	}

	start := time.Now()
	defer func(start time.Time) {
		stats.VolumeServerVacuumingHistogram.WithLabelValues("compact").Observe(time.Since(start).Seconds())
	}(start)

	resp := &volume_server_pb.VacuumVolumeCompactResponse{}
	var reported int64
	reportedAt := time.Now()
	fs, fsErr := procfs.NewDefaultFS()
	var sendErr error
	err := vs.store.CompactVolume(stream.Context(), needle.VolumeId(req.VolumeId), req.Preallocate, vs.compactionPace, func(copied int64) bool {
		// the master gives up on a compaction it does not hear from
		if copied > reported && (copied-reported >= compactReportBytes || time.Since(reportedAt) >= time.Minute) {
			resp.ProcessedBytes = copied
			if fsErr == nil && numCPU > 0 {
				if fsLa, err := fs.LoadAvg(); err == nil {
					resp.LoadAvg_1M = float32(fsLa.Load1 / float64(numCPU))
				}
			}
			if sendErr = stream.Send(resp); sendErr != nil {
				return false
			}
			reported, reportedAt = copied, time.Now()
		}
		return true
	})

	stats.VolumeServerVacuumingCompactCounter.WithLabelValues(strconv.FormatBool(err == nil && sendErr == nil)).Inc()
	if err != nil {
		glog.Errorf("failed compact volume %d: %v", req.VolumeId, err)
		return err
	}
	if sendErr != nil {
		glog.Errorf("failed compact volume %d report progress: %v", req.VolumeId, sendErr)
		return sendErr
	}

	glog.V(1).Infof("compact volume %d", req.VolumeId)
	return nil

}

func (vs *VolumeServer) VacuumVolumeCommit(ctx context.Context, req *volume_server_pb.VacuumVolumeCommitRequest) (*volume_server_pb.VacuumVolumeCommitResponse, error) {
	if err := vs.checkGrpcAdminAuth(ctx); err != nil {
		return nil, err
	}
	if err := vs.CheckMaintenanceMode(); err != nil {
		return nil, err
	}

	start := time.Now()
	defer func(start time.Time) {
		stats.VolumeServerVacuumingHistogram.WithLabelValues("commit").Observe(time.Since(start).Seconds())
	}(start)

	resp := &volume_server_pb.VacuumVolumeCommitResponse{}

	readOnly, volumeSize, err := vs.store.CommitCompactVolume(needle.VolumeId(req.VolumeId))

	if err != nil {
		glog.Errorf("failed commit volume %d: %v", req.VolumeId, err)
	} else {
		glog.V(1).Infof("commit volume %d", req.VolumeId)
	}
	stats.VolumeServerVacuumingCommitCounter.WithLabelValues(strconv.FormatBool(err == nil)).Inc()
	resp.IsReadOnly = readOnly
	resp.VolumeSize = uint64(volumeSize)
	return resp, err

}

func (vs *VolumeServer) VacuumVolumeCleanup(ctx context.Context, req *volume_server_pb.VacuumVolumeCleanupRequest) (*volume_server_pb.VacuumVolumeCleanupResponse, error) {
	if err := vs.checkGrpcAdminAuth(ctx); err != nil {
		return nil, err
	}
	if err := vs.CheckMaintenanceMode(); err != nil {
		return nil, err
	}

	resp := &volume_server_pb.VacuumVolumeCleanupResponse{}
	err := vs.store.CommitCleanupVolume(needle.VolumeId(req.VolumeId))

	if err != nil {
		glog.Errorf("failed cleanup volume %d: %v", req.VolumeId, err)
	} else {
		glog.V(1).Infof("cleanup volume %d", req.VolumeId)
	}

	return resp, err

}

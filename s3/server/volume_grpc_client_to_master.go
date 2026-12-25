package s3server

import (
	"fmt"
	"os"
	"strings"
	"time"

	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/stats"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/security"
	"hanzo.ai/s3/s3/storage/backend"
	"hanzo.ai/s3/s3/storage/erasure_coding"

	"context"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/util"
)

func (vs *VolumeServer) GetMaster(ctx context.Context) pb.ServerAddress {
	return vs.getCurrentMaster()
}

// getCurrentMaster returns vs.currentMaster under a read lock so callers
// (e.g. Ping admission) do not race with the heartbeat goroutine that
// rewrites it on leader changes.
func (vs *VolumeServer) getCurrentMaster() pb.ServerAddress {
	vs.currentMasterLock.RLock()
	defer vs.currentMasterLock.RUnlock()
	return vs.currentMaster
}

// setCurrentMaster updates vs.currentMaster under a write lock. The
// heartbeat goroutine calls this whenever it (re)connects to a master.
func (vs *VolumeServer) setCurrentMaster(master pb.ServerAddress) {
	vs.currentMasterLock.Lock()
	vs.currentMaster = master
	vs.currentMasterLock.Unlock()
}

func (vs *VolumeServer) checkWithMaster() (err error) {
	for {
		for _, master := range vs.SeedMasterNodes {
			err = operation.WithMasterServerClient(context.Background(), false, master, vs.grpcDialOption, func(masterClient master_pb.HanzoClient) error {
				resp, err := masterClient.GetMasterConfiguration(context.Background(), &master_pb.GetMasterConfigurationRequest{})
				if err != nil {
					return fmt.Errorf("get master %s configuration: %v", master, err)
				}
				vs.metricsAddress, vs.metricsIntervalSec = resp.MetricsAddress, int(resp.MetricsIntervalSeconds)
				backend.LoadFromPbStorageBackends(resp.StorageBackends)
				return nil
			})
			if err == nil {
				return
			} else {
				glog.V(0).Infof("checkWithMaster %s: %v", master, err)
			}
		}
		time.Sleep(1790 * time.Millisecond)
	}
}

func (vs *VolumeServer) heartbeat() {

	glog.V(0).Infof("Volume server start with seed master nodes: %v", vs.SeedMasterNodes)
	vs.store.SetDataCenter(vs.dataCenter)
	vs.store.SetRack(vs.rack)

	grpcDialOption := security.LoadClientTLS(util.GetViper(), "grpc.volume")

	var err error
	var newLeader pb.ServerAddress
	duplicateRetryCount := 0
	for vs.isHeartbeating {
		for _, master := range vs.SeedMasterNodes {
			if newLeader != "" {
				// the new leader may actually is the same master
				// need to wait a bit before adding itself
				time.Sleep(3 * time.Second)
				master = newLeader
			}
			vs.store.MasterAddress = master
			newLeader, err = vs.doHeartbeatWithRetry(master, grpcDialOption, vs.pulsePeriod, duplicateRetryCount)
			if err != nil {
				glog.V(0).Infof("heartbeat to %s error: %v", master, err)

				// Check if this is a duplicate UUID retry error
				if strings.Contains(err.Error(), "duplicate UUIDs detected, retrying connection") {
					duplicateRetryCount++
					retryDelay := time.Duration(1<<(duplicateRetryCount-1)) * 2 * time.Second // exponential backoff: 2s, 4s, 8s
					glog.V(0).Infof("Waiting %v before retrying due to duplicate UUID detection...", retryDelay)
					time.Sleep(retryDelay)
				} else {
					// Regular error, reset duplicate retry count
					duplicateRetryCount = 0
					time.Sleep(vs.pulsePeriod)
				}

				stats.VolumeServerMasterDisconnections.WithLabelValues(master.String()).Inc()
				newLeader = ""
				vs.store.MasterAddress = ""
			} else {
				// Successful connection, reset retry count
				duplicateRetryCount = 0
			}
			if !vs.isHeartbeating {
				break
			}
		}
	}
}

func (vs *VolumeServer) StopHeartbeat() (isAlreadyStopping bool) {
	if !vs.isHeartbeating {
		return true
	}
	vs.isHeartbeating = false
	close(vs.stopChan)
	return false
}

func (vs *VolumeServer) doHeartbeatWithRetry(masterAddress pb.ServerAddress, grpcDialOption pb.DialOption, sleepInterval time.Duration, duplicateRetryCount int) (newLeader pb.ServerAddress, err error) {

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The master service is served over the native ZAP transport; WithMasterClient
	// dials it (ToMasterZapAddress) over the masterPool and holds the connection
	// for the lifetime of fn — i.e. for the whole heartbeat stream below. The
	// named returns (newLeader, err) are set from inside the closure.
	clientErr := pb.WithMasterClient(ctx, true, masterAddress, grpcDialOption, false, func(client master_pb.HanzoClient) error {
		newLeader, err = vs.runHeartbeatStream(ctx, client, masterAddress, sleepInterval, duplicateRetryCount)
		return err
	})
	if clientErr != nil && err == nil {
		err = clientErr
	}
	return newLeader, err
}

// runHeartbeatStream opens and pumps the bidirectional SendHeartbeat stream over
// the given master client (ZAP-backed) until the stream ends, a new leader is
// observed, or the volume server stops. Split out of doHeartbeatWithRetry so the
// connection lifetime is scoped to pb.WithMasterClient's fn.
func (vs *VolumeServer) runHeartbeatStream(ctx context.Context, client master_pb.HanzoClient, masterAddress pb.ServerAddress, sleepInterval time.Duration, duplicateRetryCount int) (newLeader pb.ServerAddress, err error) {
	stream, err := client.SendHeartbeat(ctx)
	if err != nil {
		glog.V(0).Infof("SendHeartbeat to %s: %v", masterAddress, err)
		return "", err
	}
	// The master conn is a SHARED pooled conn (masterPool) that outlives this
	// fn — the old dedicated gRPC ClientConn was torn down on return, releasing
	// the server stream; the pooled conn is not. Half-close on every exit
	// (new-leader, recv/send error) so the master's SendHeartbeat handler
	// observes stream-end and releases instead of leaking a goroutine per
	// leader-change.
	defer func() { _ = stream.CloseSend() }()
	glog.V(0).Infof("Heartbeat to: %v", masterAddress)
	vs.setCurrentMaster(masterAddress)

	doneChan := make(chan error, 1)
	refresh := make(chan struct{}, 1)

	go func() {
		for {
			in, err := stream.Recv()
			if err != nil {
				doneChan <- err
				return
			}
			if len(in.DuplicatedUuids) > 0 {
				var duplicateDir []string
				for _, loc := range vs.store.Locations {
					for _, uuid := range in.DuplicatedUuids {
						if uuid == loc.DirectoryUuid {
							duplicateDir = append(duplicateDir, loc.Directory)
						}
					}
				}

				// Implement retry logic for potential race conditions
				const maxRetries = 3
				if duplicateRetryCount < maxRetries {
					retryDelay := time.Duration(1<<duplicateRetryCount) * 2 * time.Second // exponential backoff: 2s, 4s, 8s
					glog.Errorf("Master reported duplicate volume directories: %v (retry %d/%d)", duplicateDir, duplicateRetryCount+1, maxRetries)
					glog.Errorf("This might be due to a race condition during reconnection. Waiting %v before retrying...", retryDelay)

					// Return error to trigger retry with increased count
					doneChan <- fmt.Errorf("duplicate UUIDs detected, retrying connection (attempt %d/%d)", duplicateRetryCount+1, maxRetries)
					return
				} else {
					// After max retries, this is likely a real duplicate
					glog.Errorf("Shut down Volume Server due to persistent duplicate volume directories after %d retries: %v", maxRetries, duplicateDir)
					glog.Errorf("Please check if another volume server is using the same directory")
					os.Exit(1)
				}
			}
			volumeOptsChanged := false
			if vs.store.GetPreallocate() != in.GetPreallocate() {
				vs.store.SetPreallocate(in.GetPreallocate())
				volumeOptsChanged = true
			}
			if in.GetVolumeSizeLimit() != 0 && vs.store.GetVolumeSizeLimit() != in.GetVolumeSizeLimit() {
				vs.store.SetVolumeSizeLimit(in.GetVolumeSizeLimit())
				volumeOptsChanged = true
			}
			if volumeOptsChanged {
				select {
				case refresh <- struct{}{}:
				default:
				}
			}
			if in.GetLeader() != "" {
				current := vs.getCurrentMaster()
				if !current.Equals(pb.ServerAddress(in.GetLeader())) {
					glog.V(0).Infof("Volume Server found a new master newLeader: %v instead of %v", in.GetLeader(), current)
					newLeader = pb.ServerAddress(in.GetLeader())
					doneChan <- nil
					return
				}
			}
		}
	}()

	// which heartbeats are due, and the collection that is running, if any
	fullDue, ecDue := true, true
	var collected <-chan []*master_pb.Heartbeat

	volumeTickChan := time.NewTicker(sleepInterval)
	defer volumeTickChan.Stop()
	ecShardTickChan := time.NewTicker(17 * sleepInterval)
	defer ecShardTickChan.Stop()
	dataCenter := vs.store.GetDataCenter()
	rack := vs.store.GetRack()
	ip := vs.store.Ip
	port := uint32(vs.store.Port)
	for {
		if collected == nil && (fullDue || ecDue) {
			collected = vs.collectHeartbeats(ctx, fullDue, ecDue)
			fullDue, ecDue = false, false
		}
		// Changes wait while a collection runs, so that what was collected
		// before a change never reaches the master after it.
		newVolumes, newEcShards := vs.store.NewVolumesChan, vs.store.NewEcShardsChan
		deletedVolumes, deletedEcShards := vs.store.DeletedVolumesChan, vs.store.DeletedEcShardsChan
		if collected != nil {
			newVolumes, newEcShards, deletedVolumes, deletedEcShards = nil, nil, nil, nil
		}
		select {
		case beats := <-collected:
			collected = nil
			for _, beat := range beats {
				if err = stream.Send(beat); err != nil {
					glog.V(0).Infof("Volume Server Failed to talk with master %s: %v", masterAddress, err)
					return "", err
				}
			}
		case <-refresh:
			fullDue = true
		case stateMessage, ok := <-vs.store.StateUpdateChan:
			if !ok || stateMessage == nil {
				return "", nil
			}
			stateBeat := &master_pb.Heartbeat{
				Ip:         ip,
				Port:       port,
				DataCenter: dataCenter,
				Rack:       rack,
				State:      stateMessage,
			}
			glog.V(0).Infof("volume server %s:%d updates state to %v", vs.store.Ip, vs.store.Port, stateMessage)
			if err = stream.Send(stateBeat); err != nil {
				glog.V(0).Infof("Volume Server Failed to update state to master %s: %v", masterAddress, err)
				return "", err
			}
		case first, ok := <-newVolumes:
			if !ok || first == nil {
				return "", nil
			}
			volumes := util.DrainChannel(vs.store.NewVolumesChan, first)
			deltaBeat := &master_pb.Heartbeat{
				Ip:         ip,
				Port:       port,
				DataCenter: dataCenter,
				Rack:       rack,
				NewVolumes: volumes,
			}
			for _, v := range volumes {
				glog.V(0).Infof("volume server %s:%d adds volume %d", vs.store.Ip, vs.store.Port, v.Id)
			}
			if err = stream.Send(deltaBeat); err != nil {
				glog.V(0).Infof("Volume Server Failed to update to master %s: %v", masterAddress, err)
				return "", err
			}
		case first, ok := <-newEcShards:
			if !ok || first == nil {
				return "", nil
			}
			shards := util.DrainChannel(vs.store.NewEcShardsChan, first)
			deltaBeat := &master_pb.Heartbeat{
				Ip:          ip,
				Port:        port,
				DataCenter:  dataCenter,
				Rack:        rack,
				NewEcShards: shards,
			}
			for _, s := range shards {
				si := erasure_coding.ShardsInfoFromVolumeEcShardInformationMessage(s)
				glog.V(0).Infof("volume server %s:%d adds ec shards to %d [%s]", vs.store.Ip, vs.store.Port, s.Id, si.String())
			}
			if err = stream.Send(deltaBeat); err != nil {
				glog.V(0).Infof("Volume Server Failed to update to master %s: %v", masterAddress, err)
				return "", err
			}
		case first, ok := <-deletedVolumes:
			if !ok || first == nil {
				return "", nil
			}
			volumes := util.DrainChannel(vs.store.DeletedVolumesChan, first)
			deltaBeat := &master_pb.Heartbeat{
				Ip:             ip,
				Port:           port,
				DataCenter:     dataCenter,
				Rack:           rack,
				DeletedVolumes: volumes,
			}
			for _, v := range volumes {
				glog.V(0).Infof("volume server %s:%d deletes volume %d", vs.store.Ip, vs.store.Port, v.Id)
			}
			if err = stream.Send(deltaBeat); err != nil {
				glog.V(0).Infof("Volume Server Failed to update to master %s: %v", masterAddress, err)
				return "", err
			}
		case first, ok := <-deletedEcShards:
			if !ok || first == nil {
				return "", nil
			}
			shards := util.DrainChannel(vs.store.DeletedEcShardsChan, first)
			deltaBeat := &master_pb.Heartbeat{
				Ip:              ip,
				Port:            port,
				DataCenter:      dataCenter,
				Rack:            rack,
				DeletedEcShards: shards,
			}
			for _, s := range shards {
				glog.V(0).Infof("volume server %s:%d deletes ec shard %d:%s", vs.store.Ip, vs.store.Port, s.Id,
					erasure_coding.ShardsInfoFromVolumeEcShardInformationMessage(s).String())
			}
			if err = stream.Send(deltaBeat); err != nil {
				glog.V(0).Infof("Volume Server Failed to update to master %s: %v", masterAddress, err)
				return "", err
			}
		case <-volumeTickChan.C:
			glog.V(4).Infof("volume server %s:%d heartbeat", vs.store.Ip, vs.store.Port)
			if collected == nil {
				fullDue = true
			} else if err = stream.Send(&master_pb.Heartbeat{}); err != nil {
				// An empty heartbeat changes nothing on the master; it says
				// the server is here while its disks are slow to answer.
				glog.V(0).Infof("Volume Server Failed to talk with master %s: %v", masterAddress, err)
				return "", err
			}
		case <-ecShardTickChan.C:
			glog.V(4).Infof("volume server %s:%d ec heartbeat", vs.store.Ip, vs.store.Port)
			ecDue = true
		case err = <-doneChan:
			return
		case <-vs.stopChan:
			var volumeMessages []*master_pb.VolumeInformationMessage
			emptyBeat := &master_pb.Heartbeat{
				Ip:           ip,
				Port:         port,
				PublicUrl:    vs.store.PublicUrl,
				MaxFileKey:   uint64(0),
				DataCenter:   dataCenter,
				Rack:         rack,
				Volumes:      volumeMessages,
				HasNoVolumes: len(volumeMessages) == 0,
			}
			glog.V(1).Infof("volume server %s:%d stops and deletes all volumes", vs.store.Ip, vs.store.Port)
			if err = stream.Send(emptyBeat); err != nil {
				glog.V(0).Infof("Volume Server Failed to update to master %s: %v", masterAddress, err)
				return "", err
			}
			return
		}
	}
}

// collectHeartbeats gathers the heartbeats that are due, beside the stream loop:
// collecting waits on the lock of every volume, and a stalling disk must not
// silence the server. One collection runs at a time, across streams too.
func (vs *VolumeServer) collectHeartbeats(ctx context.Context, full, ec bool) <-chan []*master_pb.Heartbeat {
	collected := make(chan []*master_pb.Heartbeat, 1)
	go func() {
		vs.collectLock.Lock()
		defer vs.collectLock.Unlock()
		if ctx.Err() != nil {
			// the stream that asked has ended
			return
		}
		var beats []*master_pb.Heartbeat
		if full {
			vs.store.MaybeAdjustVolumeMax()
			beats = append(beats, vs.store.CollectHeartbeat())
		}
		if ec {
			beats = append(beats, vs.store.CollectErasureCodingHeartbeat())
		}
		collected <- beats
	}()
	return collected
}

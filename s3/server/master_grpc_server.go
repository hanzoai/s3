package s3server

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"hanzo.ai/s3/s3/cluster"

	"hanzo.ai/s3/s3/cluster/maintenance"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/server/constants"
	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage/backend"
	"hanzo.ai/s3/s3/util"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/topology"
)

// volumeServerSilence is how long a volume server may send no heartbeat before
// it is taken for gone: four pulses, and never under 20 seconds, so a server
// whose disk stalls stays registered.
const volumeServerSilence = max(20*time.Second, 4*constants.VolumePulsePeriod)

func (ms *MasterServer) RegisterUuids(heartbeat *master_pb.Heartbeat) (duplicated_uuids []string, err error) {
	ms.Topo.UuidAccessLock.Lock()
	defer ms.Topo.UuidAccessLock.Unlock()
	key := fmt.Sprintf("%s:%d", heartbeat.Ip, heartbeat.Port)
	if ms.Topo.UuidMap == nil {
		ms.Topo.UuidMap = make(map[string][]string)
	}
	// find whether new uuid exists
	for k, v := range ms.Topo.UuidMap {
		if k == key {
			// the same server again, on a new stream
			continue
		}
		sort.Strings(v)
		for _, id := range heartbeat.LocationUuids {
			index := sort.SearchStrings(v, id)
			if index < len(v) && v[index] == id {
				duplicated_uuids = append(duplicated_uuids, id)
				glog.Errorf("directory of %s on %s has been loaded", id, k)
			}
		}
	}
	if len(duplicated_uuids) > 0 {
		return duplicated_uuids, errors.New("volume: Duplicated volume directories were loaded")
	}

	ms.Topo.UuidMap[key] = heartbeat.LocationUuids
	glog.V(0).Infof("found new uuid:%v %v , %v", key, heartbeat.LocationUuids, ms.Topo.UuidMap)
	return nil, nil
}

func (ms *MasterServer) UnRegisterUuids(ip string, port int) {
	ms.Topo.UuidAccessLock.Lock()
	defer ms.Topo.UuidAccessLock.Unlock()
	key := fmt.Sprintf("%s:%d", ip, port)
	delete(ms.Topo.UuidMap, key)
	glog.V(0).Infof("remove volume server %v, online volume server: %v", key, ms.Topo.UuidMap)
}

// addVolumeServer finds or creates the node a heartbeat stream speaks for and
// counts the stream on it.
func (ms *MasterServer) addVolumeServer(heartbeat *master_pb.Heartbeat) (dn *topology.DataNode, duplicated []string, err error) {
	ms.volumeServerLock.Lock()
	defer ms.volumeServerLock.Unlock()

	dcName, rackName := ms.Topo.Configuration.Locate(heartbeat.Ip, heartbeat.DataCenter, heartbeat.Rack)
	rack := ms.Topo.GetOrCreateDataCenter(dcName).GetOrCreateRack(rackName)
	dn = rack.GetOrCreateDataNode(heartbeat.Ip, int(heartbeat.Port), int(heartbeat.GrpcPort), heartbeat.PublicUrl, heartbeat.Id, heartbeat.MaxVolumeCounts)
	if duplicated, err = ms.RegisterUuids(heartbeat); err != nil {
		return nil, duplicated, err
	}
	dn.Counter++
	glog.V(0).Infof("added volume server %d: %v (id=%s, ip=%v:%d) %v", dn.Counter, dn.Id(), heartbeat.Id, heartbeat.GetIp(), heartbeat.GetPort(), heartbeat.LocationUuids)
	return dn, nil, nil
}

// removeVolumeServer ends one stream's claim on dn and unregisters dn with the
// last one. A server that opened a new stream before the old one ended stays.
func (ms *MasterServer) removeVolumeServer(dn *topology.DataNode) {
	ms.volumeServerLock.Lock()
	defer ms.volumeServerLock.Unlock()

	dn.Counter--
	if dn.Counter > 0 {
		glog.V(0).Infof("disconnect phantom volume server %s:%d remaining %d", dn.Ip, dn.Port, dn.Counter)
		return
	}

	message := &master_pb.VolumeLocation{
		DataCenter: dn.GetDataCenterId(),
		Url:        dn.Url(),
		PublicUrl:  dn.PublicUrl,
		GrpcPort:   uint32(dn.GrpcPort),
	}
	for _, v := range dn.GetVolumes() {
		message.DeletedVids = append(message.DeletedVids, uint32(v.Id))
	}
	for _, s := range dn.GetEcShards() {
		message.DeletedEcVids = append(message.DeletedEcVids, uint32(s.VolumeId))
	}

	ms.Topo.UnRegisterDataNode(dn)
	glog.V(0).Infof("unregister disconnected volume server %s:%d", dn.Ip, dn.Port)
	ms.UnRegisterUuids(dn.Ip, dn.Port)

	if ms.Topo.IsWriter() && (len(message.DeletedVids) > 0 || len(message.DeletedEcVids) > 0) {
		ms.broadcastToClients(&master_pb.KeepConnectedResponse{VolumeLocation: message})
	}
}

// heartbeats reads stream on the side, so the caller can stop waiting for a
// server that went silent. The reader ends with the stream: at its error, or at
// the first frame after done is closed.
func heartbeats(stream master_pb.Hanzo_SendHeartbeatServer, done <-chan struct{}) <-chan received {
	ch := make(chan received)
	go func() {
		for {
			heartbeat, err := stream.Recv()
			select {
			case ch <- received{heartbeat, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

type received struct {
	heartbeat *master_pb.Heartbeat
	err       error
}

func (ms *MasterServer) SendHeartbeat(stream master_pb.Hanzo_SendHeartbeatServer) error {
	var dn *topology.DataNode
	// the address for the log; a later stream of the same server writes dn
	var peer string

	defer func() {
		if dn != nil {
			ms.removeVolumeServer(dn)
		}
	}()

	done := make(chan struct{})
	defer close(done)
	incoming := heartbeats(stream, done)
	silence := time.NewTimer(volumeServerSilence)
	defer silence.Stop()

	for {
		// Only the wait counts: the time this loop takes over a heartbeat is
		// not the server's silence.
		silence.Reset(volumeServerSilence)
		var heartbeat *master_pb.Heartbeat
		var err error
		select {
		case r := <-incoming:
			heartbeat, err = r.heartbeat, r.err
		case <-silence.C:
			err = fmt.Errorf("no heartbeat for %v", volumeServerSilence)
		}
		if err != nil {
			// Graceful shutdown on either side cancels the stream; don't warn.
			canceled := errors.Is(err, context.Canceled)
			switch {
			case canceled && dn != nil:
				glog.V(1).Infof("SendHeartbeat.Recv server %s canceled: %v", peer, err)
			case canceled:
				glog.V(1).Infof("SendHeartbeat.Recv canceled: %v", err)
			case dn != nil:
				glog.Warningf("SendHeartbeat.Recv server %s: %v", peer, err)
			default:
				glog.Warningf("SendHeartbeat.Recv: %v", err)
			}
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("error").Inc()
			return err
		}

		if !ms.Topo.IsWriter() {
			// tell the volume servers about the leader
			newLeader, err := ms.Topo.MaybeWriter()
			if err != nil || newLeader == "" {
				glog.Warningf("SendHeartbeat find leader: %v, %v", newLeader, err)
				return topology.ErrNotWriter
			}
			if err := stream.Send(&master_pb.HeartbeatResponse{
				Leader: string(newLeader),
			}); err != nil {
				if dn != nil {
					glog.Warningf("SendHeartbeat.Send response to %s:%d %v", dn.Ip, dn.Port, err)
				} else {
					glog.Warningf("SendHeartbeat.Send response %v", err)
				}
				return err
			}
			continue
		}

		ms.Topo.Sequence.SetMax(heartbeat.MaxFileKey)
		if dn == nil {
			// Skip delta heartbeat for volume server versions  better than 3.28 https://github.com/hanzoai/s3/pull/3630
			if heartbeat.Ip == "" {
				continue
			} // ToDo must be removed after update major version
			node, uuidlist, err := ms.addVolumeServer(heartbeat)
			if err != nil {
				if stream_err := stream.Send(&master_pb.HeartbeatResponse{
					DuplicatedUuids: uuidlist,
				}); stream_err != nil {
					glog.Warningf("SendHeartbeat.Send DuplicatedDirectory response to %s:%d %v", heartbeat.Ip, heartbeat.Port, stream_err)
					return stream_err
				}
				return err
			}
			dn, peer = node, fmt.Sprintf("%s:%d", heartbeat.Ip, heartbeat.Port)

			if err := stream.Send(&master_pb.HeartbeatResponse{
				VolumeSizeLimit: uint64(ms.option.VolumeSizeLimitMB) * 1024 * 1024,
				Preallocate:     ms.preallocateSize > 0,
			}); err != nil {
				glog.Warningf("SendHeartbeat.Send volume size to %s:%d %v", dn.Ip, dn.Port, err)
				return err
			}
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("dataNode").Inc()
		}

		dn.AdjustMaxVolumeCounts(heartbeat.MaxVolumeCounts)
		dn.UpdateDiskTags(heartbeat.DiskTags)

		glog.V(4).Infof("master received heartbeat %s", heartbeat.String())
		stats.MasterReceivedHeartbeatCounter.WithLabelValues("total").Inc()

		if heartbeat.State != nil {
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("stateUpdates").Inc()

			updated := false
			dn.Lock()
			if dn.MaintenanceMode != heartbeat.State.GetMaintenance() {
				updated = true
				dn.MaintenanceMode = heartbeat.State.GetMaintenance()
			}
			dn.Unlock()

			if updated {
				glog.V(1).Infof("master sees state update from %s: %v", dn.Url(), heartbeat.State)
			}
		}

		message := &master_pb.VolumeLocation{
			Url:        dn.Url(),
			PublicUrl:  dn.PublicUrl,
			DataCenter: dn.GetDataCenterId(),
			GrpcPort:   uint32(dn.GrpcPort),
		}
		if len(heartbeat.NewVolumes) > 0 {
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("newVolumes").Inc()
		}
		if len(heartbeat.DeletedVolumes) > 0 {
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("deletedVolumes").Inc()
		}
		if len(heartbeat.NewVolumes) > 0 || len(heartbeat.DeletedVolumes) > 0 {
			// process delta volume ids if exists for fast volume id updates
			for _, volInfo := range heartbeat.NewVolumes {
				message.NewVids = append(message.NewVids, volInfo.Id)
			}
			for _, volInfo := range heartbeat.DeletedVolumes {
				message.DeletedVids = append(message.DeletedVids, volInfo.Id)
			}
			// update master internal volume layouts
			ms.Topo.IncrementalSyncDataNodeRegistration(heartbeat.NewVolumes, heartbeat.DeletedVolumes, dn)
		}

		if len(heartbeat.Volumes) > 0 || heartbeat.HasNoVolumes {
			if heartbeat.Ip != "" {
				dcName, rackName := ms.Topo.Configuration.Locate(heartbeat.Ip, heartbeat.DataCenter, heartbeat.Rack)
				ms.Topo.DataNodeRegistration(dcName, rackName, dn)
			}

			// process heartbeat.Volumes
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("Volumes").Inc()
			newVolumes, deletedVolumes := ms.Topo.SyncDataNodeRegistration(heartbeat.Volumes, dn)

			for _, v := range newVolumes {
				glog.V(1).Infof("master see new volume %d from %s", uint32(v.Id), dn.Url())
				message.NewVids = append(message.NewVids, uint32(v.Id))
			}
			for _, v := range deletedVolumes {
				glog.V(1).Infof("master see deleted volume %d from %s", uint32(v.Id), dn.Url())
				message.DeletedVids = append(message.DeletedVids, uint32(v.Id))
			}
		}

		if len(heartbeat.NewEcShards) > 0 || len(heartbeat.DeletedEcShards) > 0 {
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("newEcShards").Inc()
			// update master internal volume layouts
			ms.Topo.IncrementalSyncDataNodeEcShards(heartbeat.NewEcShards, heartbeat.DeletedEcShards, dn)

			for _, s := range heartbeat.NewEcShards {
				message.NewEcVids = append(message.NewEcVids, s.Id)
			}
			for _, s := range heartbeat.DeletedEcShards {
				if dn.HasEcShards(needle.VolumeId(s.Id)) {
					continue
				}
				message.DeletedEcVids = append(message.DeletedEcVids, s.Id)
			}

		}

		if len(heartbeat.EcShards) > 0 || heartbeat.HasNoEcShards {
			stats.MasterReceivedHeartbeatCounter.WithLabelValues("ecShards").Inc()
			glog.V(4).Infof("master received ec shards from %s: %+v", dn.Url(), heartbeat.EcShards)
			newShards, deletedShards := ms.Topo.SyncDataNodeEcShards(heartbeat.EcShards, dn)

			// broadcast the ec vid changes to master clients
			for _, s := range newShards {
				message.NewEcVids = append(message.NewEcVids, uint32(s.VolumeId))
			}
			for _, s := range deletedShards {
				if dn.HasVolumesById(s.VolumeId) {
					continue
				}
				message.DeletedEcVids = append(message.DeletedEcVids, uint32(s.VolumeId))
			}

		}
		if len(message.NewVids) > 0 || len(message.DeletedVids) > 0 || len(message.NewEcVids) > 0 || len(message.DeletedEcVids) > 0 {
			ms.broadcastToClients(&master_pb.KeepConnectedResponse{VolumeLocation: message})
		}
	}
}

// KeepConnected keep a stream gRPC call to the master. Used by clients to know the master is up.
// And clients gets the up-to-date list of volume locations
func (ms *MasterServer) KeepConnected(stream master_pb.Hanzo_KeepConnectedServer) error {

	req, recvErr := stream.Recv()
	if recvErr != nil {
		return recvErr
	}

	if !ms.Topo.IsWriter() {
		return ms.informNewLeader(stream)
	}

	clientAddress := req.ClientAddress
	// Ensure that the clientAddress is unique.
	if clientAddress == "" {
		clientAddress = uuid.New().String()
	}
	peerAddress := pb.ServerAddress(clientAddress)

	// buffer by 1 so we don't end up getting stuck writing to stopChan forever
	stopChan := make(chan bool, 1)

	clientName, messageChan := ms.addClient(req.FilerGroup, req.ClientType, peerAddress)
	for _, update := range ms.Cluster.AddClusterNode(req.FilerGroup, req.ClientType, cluster.DataCenter(req.DataCenter), cluster.Rack(req.Rack), peerAddress, req.Version) {
		glog.V(1).Infof("Cluster: %s node %s added to group '%s'", req.ClientType, peerAddress, req.FilerGroup)
		ms.broadcastToClients(update)
	}
	if req.ClientType == cluster.FilerType && ms.LockRingManager != nil {
		ms.LockRingManager.AddServer(cluster.FilerGroupName(req.FilerGroup), peerAddress)
	}

	defer func() {
		removed := ms.deleteClient(clientName, messageChan)
		for _, update := range ms.Cluster.RemoveClusterNode(req.FilerGroup, req.ClientType, peerAddress) {
			ms.broadcastToClients(update)
		}
		if removed && req.ClientType == cluster.FilerType && ms.LockRingManager != nil {
			ms.LockRingManager.RemoveServer(cluster.FilerGroupName(req.FilerGroup), peerAddress)
		}
	}()

	// Send volume locations to the client
	volumeLocations := ms.Topo.ToVolumeLocations()
	if len(volumeLocations) == 0 {
		// Always send at least one message with leader info so the client can unblock
		leader, _ := ms.Topo.Writer()
		if sendErr := stream.Send(&master_pb.KeepConnectedResponse{
			VolumeLocation: &master_pb.VolumeLocation{
				Leader: string(leader),
			},
		}); sendErr != nil {
			return sendErr
		}
	} else {
		for i, message := range volumeLocations {
			if i == 0 {
				if leader, err := ms.Topo.Writer(); err == nil {
					message.Leader = string(leader)
				}
			}
			if sendErr := stream.Send(&master_pb.KeepConnectedResponse{VolumeLocation: message}); sendErr != nil {
				return sendErr
			}
		}
	}

	if initialLockRingUpdate := ms.initialLockRingUpdate(req.ClientType, req.FilerGroup); initialLockRingUpdate != nil {
		if sendErr := stream.Send(initialLockRingUpdate); sendErr != nil {
			return sendErr
		}
	}

	// Send initial add-node notifications for all peers already connected in the
	// same (filerGroup, clientType). Without this snapshot, peers reconnecting
	// after a transient master lease blip only learn about peers joining AFTER
	// them, permanently leaving half the filer replication mesh disconnected.
	// Because ms.addClient and ms.Cluster.AddClusterNode already ran above, any
	// peer joining after this snapshot arrives on messageChan, so there is no gap.
	for _, peerUpdate := range ms.initialClusterPeerUpdates(req.ClientType, req.FilerGroup, peerAddress) {
		if sendErr := stream.Send(peerUpdate); sendErr != nil {
			return sendErr
		}
	}

	go func() {
		for {
			_, err := stream.Recv()
			if err != nil {
				glog.V(2).Infof("- client %v: %v", clientName, err)
				go func() {
					// consume message chan to avoid deadlock, go routine exit when message chan is closed
					for range messageChan {
						// no op
					}
				}()
				close(stopChan)
				return
			}
		}
	}()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case message, ok := <-messageChan:
			if !ok || message == nil {
				return nil
			}
			if err := stream.Send(message); err != nil {
				glog.V(0).Infof("=> client %v: %+v", clientName, message)
				return err
			}
		case <-ticker.C:
			if !ms.Topo.IsWriter() {
				stats.MasterRaftIsleader.Set(0)
				stats.MasterAdminLock.Reset()
				stats.MasterReplicaPlacementMismatch.Reset()
				return ms.informNewLeader(stream)
			} else {
				stats.MasterRaftIsleader.Set(1)
			}
		case <-stopChan:
			return nil
		}
	}

}

func (ms *MasterServer) initialLockRingUpdate(clientType string, filerGroup string) *master_pb.KeepConnectedResponse {
	if ms.LockRingManager == nil {
		return nil
	}
	// Filers are ring members; S3 gateways are lock clients that need the same
	// view to dial a key's primary directly. Both get the initial snapshot;
	// later membership changes already broadcast to every connected client.
	if clientType != cluster.FilerType && clientType != cluster.S3Type {
		return nil
	}

	update := ms.LockRingManager.GetLastUpdate(cluster.FilerGroupName(filerGroup))
	if update == nil {
		return nil
	}

	return &master_pb.KeepConnectedResponse{
		LockRingUpdate: update,
	}
}

func (ms *MasterServer) initialClusterPeerUpdates(clientType string, filerGroup string, self pb.ServerAddress) []*master_pb.KeepConnectedResponse {
	if ms.Cluster == nil {
		return nil
	}
	nodes := ms.Cluster.ListClusterNode(cluster.FilerGroupName(filerGroup), clientType)
	if len(nodes) == 0 {
		return nil
	}
	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].Address < nodes[j].Address
	})
	updates := make([]*master_pb.KeepConnectedResponse, 0, len(nodes))
	for _, node := range nodes {
		if node.Address.Equals(self) {
			continue
		}
		updates = append(updates, &master_pb.KeepConnectedResponse{
			ClusterNodeUpdate: &master_pb.ClusterNodeUpdate{
				FilerGroup:  filerGroup,
				NodeType:    clientType,
				Address:     string(node.Address),
				IsAdd:       true,
				CreatedAtNs: node.CreatedTs.UnixNano(),
			},
		})
	}
	return updates
}

func (ms *MasterServer) broadcastToClients(message *master_pb.KeepConnectedResponse) {
	if message == nil {
		return
	}
	ms.clientChansLock.RLock()
	for client, ch := range ms.clientChans {
		select {
		case ch <- message:
			glog.V(4).Infof("send message to %s", client)
		default:
			stats.MasterBroadcastToFullErrorCounter.Inc()
			glog.Errorf("broadcastToClients %s message full", client)
		}
	}
	ms.clientChansLock.RUnlock()
}

// broadcastVolumeLocationsToClients notifies connected clients about newly created volume locations.
func (ms *MasterServer) broadcastVolumeLocationsToClients(locations []*master_pb.VolumeLocation) {
	for _, location := range locations {
		ms.broadcastToClients(&master_pb.KeepConnectedResponse{VolumeLocation: location})
	}
}

func (ms *MasterServer) informNewLeader(stream master_pb.Hanzo_KeepConnectedServer) error {
	leader, err := ms.Topo.Writer()
	if err != nil {
		glog.Errorf("topo leader: %v", err)
		return topology.ErrNotWriter
	}
	if err := stream.Send(&master_pb.KeepConnectedResponse{
		VolumeLocation: &master_pb.VolumeLocation{
			Leader: string(leader),
		},
	}); err != nil {
		return err
	}
	return nil
}

func (ms *MasterServer) addClient(filerGroup, clientType string, clientAddress pb.ServerAddress) (clientName string, messageChan chan *master_pb.KeepConnectedResponse) {
	clientName = filerGroup + "." + clientType + "@" + string(clientAddress)
	glog.V(0).Infof("+ client %v", clientName)

	// we buffer this because otherwise we end up in a potential deadlock where
	// the KeepConnected loop is no longer listening on this channel but we're
	// trying to send to it in SendHeartbeat and so we can't lock the
	// clientChansLock to remove the channel and we're stuck writing to it
	messageChan = make(chan *master_pb.KeepConnectedResponse, 10000)

	ms.clientChansLock.Lock()
	if prevChan, ok := ms.clientChans[clientName]; ok {
		close(prevChan)
	}
	ms.clientChans[clientName] = messageChan
	ms.clientChansLock.Unlock()
	return
}

func (ms *MasterServer) deleteClient(clientName string, messageChan chan *master_pb.KeepConnectedResponse) bool {
	glog.V(0).Infof("- client %v", clientName)
	ms.clientChansLock.Lock()
	defer ms.clientChansLock.Unlock()
	// close message chan, so that the KeepConnected go routine can exit.
	// Only close and delete if our channel is still the active entry; a newer
	// connection with the same clientName may have already superseded us.
	if clientChan, ok := ms.clientChans[clientName]; ok && clientChan == messageChan {
		close(clientChan)
		delete(ms.clientChans, clientName)
		return true
	}
	return false
}

func findClientAddress(ctx context.Context, grpcPort uint32) string {
	// The ZAP transport exposes no peer address at the stream seam; every caller
	// (heartbeat, KeepConnected, SubscribeMetadata) carries the client's address
	// in its request payload instead. Nothing to derive from ctx here.
	_, _ = ctx, grpcPort
	return ""

}

func (ms *MasterServer) GetMasterConfiguration(ctx context.Context, req *master_pb.GetMasterConfigurationRequest) (*master_pb.GetMasterConfigurationResponse, error) {

	// tell the volume servers about the leader
	leader, _ := ms.Topo.Writer()

	// MIGRATION: expose maintenance scripts for admin server seeding. Remove after March 2027.
	v := util.GetViper()
	maintenanceScripts := v.GetString("master.maintenance.scripts")
	maintenanceSleepMinutes := v.GetInt("master.maintenance.sleep_minutes")
	if maintenanceSleepMinutes <= 0 {
		maintenanceSleepMinutes = maintenance.DefaultMaintenanceSleepMinutes
	}

	resp := &master_pb.GetMasterConfigurationResponse{
		MetricsAddress:          ms.option.MetricsAddress,
		MetricsIntervalSeconds:  uint32(ms.option.MetricsIntervalSec),
		StorageBackends:         backend.ToPbStorageBackends(),
		DefaultReplication:      ms.option.DefaultReplicaPlacement,
		VolumeSizeLimitMB:       uint32(ms.option.VolumeSizeLimitMB),
		VolumePreallocate:       ms.option.VolumePreallocate,
		Leader:                  string(leader),
		MaintenanceScripts:      maintenanceScripts,
		MaintenanceSleepMinutes: uint32(maintenanceSleepMinutes),
	}

	return resp, nil
}

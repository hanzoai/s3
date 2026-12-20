// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package s3server

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/pb/rpc"
	"hanzo.ai/s3/s3/security"
	"hanzo.ai/s3/s3/storage"
	"hanzo.ai/s3/s3/storage/needle"
)

// --- In-Process Filer Client ---

type localFilerClient struct {
	fs   *FilerServer
	addr pb.ServerAddress
}

// NewLocalFilerClient returns a filer_pb.HanzoFilerClient that invokes unary
// and ListEntries calls directly on fs in-process with zero TCP/ZAP/protobuf
// serialization overhead. Long-lived streaming RPCs fall back to the ZAP
// transport seamlessly.
func NewLocalFilerClient(fs *FilerServer, addr pb.ServerAddress) filer_pb.HanzoFilerClient {
	return &localFilerClient{fs: fs, addr: addr}
}

func (c *localFilerClient) LookupDirectoryEntry(ctx context.Context, in *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	return c.fs.LookupDirectoryEntry(ctx, in)
}

type inMemListEntriesStream struct {
	ctx   context.Context
	items []*filer_pb.ListEntriesResponse
	idx   int
}

func (s *inMemListEntriesStream) Context() context.Context { return s.ctx }
func (s *inMemListEntriesStream) Send(resp *filer_pb.ListEntriesResponse) error {
	s.items = append(s.items, resp)
	return nil
}
func (s *inMemListEntriesStream) Recv() (*filer_pb.ListEntriesResponse, error) {
	if s.idx >= len(s.items) {
		return nil, io.EOF
	}
	item := s.items[s.idx]
	s.idx++
	return item, nil
}

func (c *localFilerClient) ListEntries(ctx context.Context, in *filer_pb.ListEntriesRequest) (rpc.ServerStream[filer_pb.ListEntriesResponse], error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s := &inMemListEntriesStream{ctx: ctx}
	if err := c.fs.ListEntries(in, s); err != nil {
		return nil, err
	}
	return s, nil
}

func (c *localFilerClient) CreateEntry(ctx context.Context, in *filer_pb.CreateEntryRequest) (*filer_pb.CreateEntryResponse, error) {
	return c.fs.CreateEntry(ctx, in)
}
func (c *localFilerClient) UpdateEntry(ctx context.Context, in *filer_pb.UpdateEntryRequest) (*filer_pb.UpdateEntryResponse, error) {
	return c.fs.UpdateEntry(ctx, in)
}
func (c *localFilerClient) TouchAccessTime(ctx context.Context, in *filer_pb.TouchAccessTimeRequest) (*filer_pb.TouchAccessTimeResponse, error) {
	return c.fs.TouchAccessTime(ctx, in)
}
func (c *localFilerClient) AppendToEntry(ctx context.Context, in *filer_pb.AppendToEntryRequest) (*filer_pb.AppendToEntryResponse, error) {
	return c.fs.AppendToEntry(ctx, in)
}
func (c *localFilerClient) DeleteEntry(ctx context.Context, in *filer_pb.DeleteEntryRequest) (*filer_pb.DeleteEntryResponse, error) {
	return c.fs.DeleteEntry(ctx, in)
}
func (c *localFilerClient) ObjectTransaction(ctx context.Context, in *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	return c.fs.ObjectTransaction(ctx, in)
}
func (c *localFilerClient) ObjectTransactionBatch(ctx context.Context, in *filer_pb.ObjectTransactionBatchRequest) (*filer_pb.ObjectTransactionBatchResponse, error) {
	return c.fs.ObjectTransactionBatch(ctx, in)
}
func (c *localFilerClient) PosixLock(ctx context.Context, in *filer_pb.PosixLockRequest) (*filer_pb.PosixLockResponse, error) {
	return c.fs.PosixLock(ctx, in)
}
func (c *localFilerClient) AtomicRenameEntry(ctx context.Context, in *filer_pb.AtomicRenameEntryRequest) (*filer_pb.AtomicRenameEntryResponse, error) {
	return c.fs.AtomicRenameEntry(ctx, in)
}
func (c *localFilerClient) AssignVolume(ctx context.Context, in *filer_pb.AssignVolumeRequest) (*filer_pb.AssignVolumeResponse, error) {
	return c.fs.AssignVolume(ctx, in)
}
func (c *localFilerClient) LookupVolume(ctx context.Context, in *filer_pb.LookupVolumeRequest) (*filer_pb.LookupVolumeResponse, error) {
	return c.fs.LookupVolume(ctx, in)
}
func (c *localFilerClient) CollectionList(ctx context.Context, in *filer_pb.CollectionListRequest) (*filer_pb.CollectionListResponse, error) {
	return c.fs.CollectionList(ctx, in)
}
func (c *localFilerClient) DeleteCollection(ctx context.Context, in *filer_pb.DeleteCollectionRequest) (*filer_pb.DeleteCollectionResponse, error) {
	return c.fs.DeleteCollection(ctx, in)
}
func (c *localFilerClient) Statistics(ctx context.Context, in *filer_pb.StatisticsRequest) (*filer_pb.StatisticsResponse, error) {
	return c.fs.Statistics(ctx, in)
}
func (c *localFilerClient) Ping(ctx context.Context, in *filer_pb.PingRequest) (*filer_pb.PingResponse, error) {
	return c.fs.Ping(ctx, in)
}
func (c *localFilerClient) GetFilerConfiguration(ctx context.Context, in *filer_pb.GetFilerConfigurationRequest) (*filer_pb.GetFilerConfigurationResponse, error) {
	return c.fs.GetFilerConfiguration(ctx, in)
}
func (c *localFilerClient) ListMetadataSubscribers(ctx context.Context, in *filer_pb.ListMetadataSubscribersRequest) (*filer_pb.ListMetadataSubscribersResponse, error) {
	return c.fs.ListMetadataSubscribers(ctx, in)
}
func (c *localFilerClient) KvGet(ctx context.Context, in *filer_pb.KvGetRequest) (*filer_pb.KvGetResponse, error) {
	return c.fs.KvGet(ctx, in)
}
func (c *localFilerClient) KvPut(ctx context.Context, in *filer_pb.KvPutRequest) (*filer_pb.KvPutResponse, error) {
	return c.fs.KvPut(ctx, in)
}
func (c *localFilerClient) CacheRemoteObjectToLocalCluster(ctx context.Context, in *filer_pb.CacheRemoteObjectToLocalClusterRequest) (*filer_pb.CacheRemoteObjectToLocalClusterResponse, error) {
	return c.fs.CacheRemoteObjectToLocalCluster(ctx, in)
}
func (c *localFilerClient) DistributedLock(ctx context.Context, in *filer_pb.LockRequest) (*filer_pb.LockResponse, error) {
	return c.fs.DistributedLock(ctx, in)
}
func (c *localFilerClient) DistributedUnlock(ctx context.Context, in *filer_pb.UnlockRequest) (*filer_pb.UnlockResponse, error) {
	return c.fs.DistributedUnlock(ctx, in)
}
func (c *localFilerClient) FindLockOwner(ctx context.Context, in *filer_pb.FindLockOwnerRequest) (*filer_pb.FindLockOwnerResponse, error) {
	return c.fs.FindLockOwner(ctx, in)
}
func (c *localFilerClient) TransferLocks(ctx context.Context, in *filer_pb.TransferLocksRequest) (*filer_pb.TransferLocksResponse, error) {
	return c.fs.TransferLocks(ctx, in)
}
func (c *localFilerClient) ReplicateLock(ctx context.Context, in *filer_pb.ReplicateLockRequest) (*filer_pb.ReplicateLockResponse, error) {
	return c.fs.ReplicateLock(ctx, in)
}
func (c *localFilerClient) MountRegister(ctx context.Context, in *filer_pb.MountRegisterRequest) (*filer_pb.MountRegisterResponse, error) {
	return c.fs.MountRegister(ctx, in)
}
func (c *localFilerClient) MountList(ctx context.Context, in *filer_pb.MountListRequest) (*filer_pb.MountListResponse, error) {
	return c.fs.MountList(ctx, in)
}

// Streaming filer RPCs fall back to the pooled ZAP transport.
func (c *localFilerClient) StreamRenameEntry(ctx context.Context, in *filer_pb.StreamRenameEntryRequest) (rpc.ServerStream[filer_pb.StreamRenameEntryResponse], error) {
	var stream rpc.ServerStream[filer_pb.StreamRenameEntryResponse]
	err := pb.WithGrpcFilerClient(true, 0, c.addr, c.fs.grpcDialOption, func(cli filer_pb.HanzoFilerClient) error {
		var e error
		stream, e = cli.StreamRenameEntry(ctx, in)
		return e
	})
	return stream, err
}
func (c *localFilerClient) StreamMutateEntry(ctx context.Context) (rpc.BidiStream[filer_pb.StreamMutateEntryRequest, filer_pb.StreamMutateEntryResponse], error) {
	var stream rpc.BidiStream[filer_pb.StreamMutateEntryRequest, filer_pb.StreamMutateEntryResponse]
	err := pb.WithGrpcFilerClient(true, 0, c.addr, c.fs.grpcDialOption, func(cli filer_pb.HanzoFilerClient) error {
		var e error
		stream, e = cli.StreamMutateEntry(ctx)
		return e
	})
	return stream, err
}
func (c *localFilerClient) TraverseBfsMetadata(ctx context.Context, in *filer_pb.TraverseBfsMetadataRequest) (rpc.ServerStream[filer_pb.TraverseBfsMetadataResponse], error) {
	var stream rpc.ServerStream[filer_pb.TraverseBfsMetadataResponse]
	err := pb.WithGrpcFilerClient(true, 0, c.addr, c.fs.grpcDialOption, func(cli filer_pb.HanzoFilerClient) error {
		var e error
		stream, e = cli.TraverseBfsMetadata(ctx, in)
		return e
	})
	return stream, err
}
func (c *localFilerClient) SubscribeMetadata(ctx context.Context, in *filer_pb.SubscribeMetadataRequest) (rpc.ServerStream[filer_pb.SubscribeMetadataResponse], error) {
	var stream rpc.ServerStream[filer_pb.SubscribeMetadataResponse]
	err := pb.WithGrpcFilerClient(true, 0, c.addr, c.fs.grpcDialOption, func(cli filer_pb.HanzoFilerClient) error {
		var e error
		stream, e = cli.SubscribeMetadata(ctx, in)
		return e
	})
	return stream, err
}
func (c *localFilerClient) SubscribeLocalMetadata(ctx context.Context, in *filer_pb.SubscribeMetadataRequest) (rpc.ServerStream[filer_pb.SubscribeMetadataResponse], error) {
	var stream rpc.ServerStream[filer_pb.SubscribeMetadataResponse]
	err := pb.WithGrpcFilerClient(true, 0, c.addr, c.fs.grpcDialOption, func(cli filer_pb.HanzoFilerClient) error {
		var e error
		stream, e = cli.SubscribeLocalMetadata(ctx, in)
		return e
	})
	return stream, err
}

// --- In-Process Master Client ---

type localMasterClient struct {
	ms   *MasterServer
	addr pb.ServerAddress
}

// NewLocalMasterClient returns a master_pb.HanzoClient that invokes unary RPCs
// directly on ms in-process with zero TCP/ZAP/protobuf serialization overhead.
func NewLocalMasterClient(ms *MasterServer, addr pb.ServerAddress) master_pb.HanzoClient {
	return &localMasterClient{ms: ms, addr: addr}
}

func (c *localMasterClient) LookupVolume(ctx context.Context, in *master_pb.LookupVolumeRequest) (*master_pb.LookupVolumeResponse, error) {
	return c.ms.LookupVolume(ctx, in)
}
func (c *localMasterClient) Assign(ctx context.Context, in *master_pb.AssignRequest) (*master_pb.AssignResponse, error) {
	return c.ms.Assign(ctx, in)
}
func (c *localMasterClient) Statistics(ctx context.Context, in *master_pb.StatisticsRequest) (*master_pb.StatisticsResponse, error) {
	return c.ms.Statistics(ctx, in)
}
func (c *localMasterClient) CollectionList(ctx context.Context, in *master_pb.CollectionListRequest) (*master_pb.CollectionListResponse, error) {
	return c.ms.CollectionList(ctx, in)
}
func (c *localMasterClient) CollectionDelete(ctx context.Context, in *master_pb.CollectionDeleteRequest) (*master_pb.CollectionDeleteResponse, error) {
	return c.ms.CollectionDelete(ctx, in)
}
func (c *localMasterClient) VolumeList(ctx context.Context, in *master_pb.VolumeListRequest) (*master_pb.VolumeListResponse, error) {
	return c.ms.VolumeList(ctx, in)
}
func (c *localMasterClient) LookupEcVolume(ctx context.Context, in *master_pb.LookupEcVolumeRequest) (*master_pb.LookupEcVolumeResponse, error) {
	return c.ms.LookupEcVolume(ctx, in)
}
func (c *localMasterClient) VacuumVolume(ctx context.Context, in *master_pb.VacuumVolumeRequest) (*master_pb.VacuumVolumeResponse, error) {
	return c.ms.VacuumVolume(ctx, in)
}
func (c *localMasterClient) DisableVacuum(ctx context.Context, in *master_pb.DisableVacuumRequest) (*master_pb.DisableVacuumResponse, error) {
	return c.ms.DisableVacuum(ctx, in)
}
func (c *localMasterClient) EnableVacuum(ctx context.Context, in *master_pb.EnableVacuumRequest) (*master_pb.EnableVacuumResponse, error) {
	return c.ms.EnableVacuum(ctx, in)
}
func (c *localMasterClient) VolumeMarkReadonly(ctx context.Context, in *master_pb.VolumeMarkReadonlyRequest) (*master_pb.VolumeMarkReadonlyResponse, error) {
	return c.ms.VolumeMarkReadonly(ctx, in)
}
func (c *localMasterClient) GetMasterConfiguration(ctx context.Context, in *master_pb.GetMasterConfigurationRequest) (*master_pb.GetMasterConfigurationResponse, error) {
	return c.ms.GetMasterConfiguration(ctx, in)
}
func (c *localMasterClient) ListClusterNodes(ctx context.Context, in *master_pb.ListClusterNodesRequest) (*master_pb.ListClusterNodesResponse, error) {
	return c.ms.ListClusterNodes(ctx, in)
}
func (c *localMasterClient) LeaseAdminToken(ctx context.Context, in *master_pb.LeaseAdminTokenRequest) (*master_pb.LeaseAdminTokenResponse, error) {
	return c.ms.LeaseAdminToken(ctx, in)
}
func (c *localMasterClient) ReleaseAdminToken(ctx context.Context, in *master_pb.ReleaseAdminTokenRequest) (*master_pb.ReleaseAdminTokenResponse, error) {
	return c.ms.ReleaseAdminToken(ctx, in)
}
func (c *localMasterClient) Ping(ctx context.Context, in *master_pb.PingRequest) (*master_pb.PingResponse, error) {
	return c.ms.Ping(ctx, in)
}
func (c *localMasterClient) RaftListClusterServers(ctx context.Context, in *master_pb.RaftListClusterServersRequest) (*master_pb.RaftListClusterServersResponse, error) {
	return c.ms.RaftListClusterServers(ctx, in)
}
func (c *localMasterClient) RaftAddServer(ctx context.Context, in *master_pb.RaftAddServerRequest) (*master_pb.RaftAddServerResponse, error) {
	return c.ms.RaftAddServer(ctx, in)
}
func (c *localMasterClient) RaftRemoveServer(ctx context.Context, in *master_pb.RaftRemoveServerRequest) (*master_pb.RaftRemoveServerResponse, error) {
	return c.ms.RaftRemoveServer(ctx, in)
}
func (c *localMasterClient) RaftLeadershipTransfer(ctx context.Context, in *master_pb.RaftLeadershipTransferRequest) (*master_pb.RaftLeadershipTransferResponse, error) {
	return c.ms.RaftLeadershipTransfer(ctx, in)
}
func (c *localMasterClient) VolumeGrow(ctx context.Context, in *master_pb.VolumeGrowRequest) (*master_pb.VolumeGrowResponse, error) {
	return c.ms.VolumeGrow(ctx, in)
}

func (c *localMasterClient) SendHeartbeat(ctx context.Context) (rpc.BidiStream[master_pb.Heartbeat, master_pb.HeartbeatResponse], error) {
	var stream rpc.BidiStream[master_pb.Heartbeat, master_pb.HeartbeatResponse]
	err := pb.WithMasterClient(ctx, true, c.addr, c.ms.grpcDialOption, false, func(cli master_pb.HanzoClient) error {
		var e error
		stream, e = cli.SendHeartbeat(ctx)
		return e
	})
	return stream, err
}
func (c *localMasterClient) KeepConnected(ctx context.Context) (rpc.BidiStream[master_pb.KeepConnectedRequest, master_pb.KeepConnectedResponse], error) {
	var stream rpc.BidiStream[master_pb.KeepConnectedRequest, master_pb.KeepConnectedResponse]
	err := pb.WithMasterClient(ctx, true, c.addr, c.ms.grpcDialOption, false, func(cli master_pb.HanzoClient) error {
		var e error
		stream, e = cli.KeepConnected(ctx)
		return e
	})
	return stream, err
}
func (c *localMasterClient) StreamAssign(ctx context.Context) (rpc.BidiStream[master_pb.AssignRequest, master_pb.AssignResponse], error) {
	var stream rpc.BidiStream[master_pb.AssignRequest, master_pb.AssignResponse]
	err := pb.WithMasterClient(ctx, true, c.addr, c.ms.grpcDialOption, false, func(cli master_pb.HanzoClient) error {
		var e error
		stream, e = cli.StreamAssign(ctx)
		return e
	})
	return stream, err
}

// --- In-Process Volume Chunk Handler ---

// WriteLocalChunk writes a single-replica needle directly to the local disk
// volume store, bypassing loopback HTTP multipart encoding/decoding. Falls back
// (handled=false) when JWT signing, replication (copyCount > 1), or non-local
// volume placement applies.
func (vs *VolumeServer) WriteLocalChunk(ctx context.Context, fid string, data []byte, mimeType string, contentMd5 string, jwt security.EncodedJwt) (*operation.UploadResult, bool, error) {
	if vs == nil || vs.store == nil {
		return nil, false, nil
	}
	if vs.guard != nil && len(vs.guard.SigningKey()) > 0 {
		return nil, false, nil
	}
	if vs.fileSizeLimitBytes > 0 && int64(len(data)) > vs.fileSizeLimitBytes {
		return nil, false, nil
	}
	if vs.concurrentUploadLimit != 0 {
		return nil, false, nil
	}
	vidStr, fidPart, ok := strings.Cut(fid, ",")
	if !ok || vidStr == "" || fidPart == "" {
		return nil, false, nil
	}
	volumeId, err := needle.NewVolumeId(vidStr)
	if err != nil {
		return nil, false, nil
	}
	localVol := vs.store.GetVolume(volumeId)
	if localVol == nil || localVol.ReplicaPlacement.GetCopyCount() > 1 {
		return nil, false, nil
	}

	n := new(needle.Needle)
	if err := n.ParsePath(fidPart); err != nil {
		return nil, false, nil
	}
	n.Data = data
	n.DataSize = uint32(len(data))
	n.Checksum = needle.NewCRC(data)
	if mimeType != "" && mimeType != "application/octet-stream" {
		n.Mime = []byte(mimeType)
		n.SetHasMime()
	}
	n.LastModified = uint64(time.Now().Unix())
	n.SetHasLastModifiedDate()

	if _, err := vs.store.WriteVolumeNeedle(volumeId, n, true, false); err != nil {
		return nil, true, fmt.Errorf("failed to write to local disk: %w", err)
	}
	return &operation.UploadResult{
		Size:       uint32(len(data)),
		ETag:       n.Etag(),
		Mime:       mimeType,
		ContentMd5: contentMd5,
	}, true, nil
}

// ReadLocalChunk reads a byte range directly from a local volume needle on disk
// (serving hot reads from the OS page cache with zero loopback HTTP overhead).
// Falls back (handled=false) when read JWT signing, EC volumes, compression, or
// chunk manifests apply.
func (vs *VolumeServer) ReadLocalChunk(ctx context.Context, fid string, offset, size int64) ([]byte, bool, error) {
	if vs == nil || vs.store == nil {
		return nil, false, nil
	}
	if vs.guard != nil && len(vs.guard.ReadSigningKey()) > 0 {
		return nil, false, nil
	}
	if vs.concurrentDownloadLimit != 0 {
		return nil, false, nil
	}
	vidStr, fidPart, ok := strings.Cut(fid, ",")
	if !ok || vidStr == "" || fidPart == "" {
		return nil, false, nil
	}
	volumeId, err := needle.NewVolumeId(vidStr)
	if err != nil {
		return nil, false, nil
	}
	if !vs.store.HasVolume(volumeId) {
		return nil, false, nil
	}
	n := new(needle.Needle)
	if err := n.ParsePath(fidPart); err != nil {
		return nil, false, nil
	}
	expectedCookie := n.Cookie
	readOption := &storage.ReadOption{
		HasSlowRead:    vs.hasSlowRead,
		ReadBufferSize: vs.readBufferSizeMB * 1024 * 1024,
	}
	count, err := vs.store.ReadVolumeNeedle(volumeId, n, readOption, nil)
	if err != nil || count < 0 {
		return nil, false, nil
	}
	if n.Cookie != expectedCookie || n.IsCompressed() || n.IsChunkedManifest() {
		return nil, false, nil
	}
	if offset < 0 || size < 0 || offset+size > int64(len(n.Data)) {
		return nil, false, nil
	}
	if offset == 0 && size == int64(len(n.Data)) {
		return n.Data, true, nil
	}
	return n.Data[offset : offset+size], true, nil
}

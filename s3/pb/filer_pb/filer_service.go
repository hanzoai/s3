// HanzoFiler service contracts (transport-free; rides zap-proto.io/go via s3/wire/filer).

package filer_pb

import (
	context "context"

	"hanzo.ai/s3/s3/pb/rpc"
)

// HanzoFilerClient is the client API for HanzoFiler service. Unary RPCs return
// the response; streaming RPCs return an rpc.* stream seam read with Recv (and,
// for the bidi RPC, written with Send).
type HanzoFilerClient interface {
	LookupDirectoryEntry(ctx context.Context, in *LookupDirectoryEntryRequest) (*LookupDirectoryEntryResponse, error)
	ListEntries(ctx context.Context, in *ListEntriesRequest) (rpc.ServerStream[ListEntriesResponse], error)
	CreateEntry(ctx context.Context, in *CreateEntryRequest) (*CreateEntryResponse, error)
	UpdateEntry(ctx context.Context, in *UpdateEntryRequest) (*UpdateEntryResponse, error)
	TouchAccessTime(ctx context.Context, in *TouchAccessTimeRequest) (*TouchAccessTimeResponse, error)
	AppendToEntry(ctx context.Context, in *AppendToEntryRequest) (*AppendToEntryResponse, error)
	DeleteEntry(ctx context.Context, in *DeleteEntryRequest) (*DeleteEntryResponse, error)
	ObjectTransaction(ctx context.Context, in *ObjectTransactionRequest) (*ObjectTransactionResponse, error)
	ObjectTransactionBatch(ctx context.Context, in *ObjectTransactionBatchRequest) (*ObjectTransactionBatchResponse, error)
	PosixLock(ctx context.Context, in *PosixLockRequest) (*PosixLockResponse, error)
	AtomicRenameEntry(ctx context.Context, in *AtomicRenameEntryRequest) (*AtomicRenameEntryResponse, error)
	StreamRenameEntry(ctx context.Context, in *StreamRenameEntryRequest) (rpc.ServerStream[StreamRenameEntryResponse], error)
	StreamMutateEntry(ctx context.Context) (rpc.BidiStream[StreamMutateEntryRequest, StreamMutateEntryResponse], error)
	AssignVolume(ctx context.Context, in *AssignVolumeRequest) (*AssignVolumeResponse, error)
	LookupVolume(ctx context.Context, in *LookupVolumeRequest) (*LookupVolumeResponse, error)
	CollectionList(ctx context.Context, in *CollectionListRequest) (*CollectionListResponse, error)
	DeleteCollection(ctx context.Context, in *DeleteCollectionRequest) (*DeleteCollectionResponse, error)
	Statistics(ctx context.Context, in *StatisticsRequest) (*StatisticsResponse, error)
	Ping(ctx context.Context, in *PingRequest) (*PingResponse, error)
	GetFilerConfiguration(ctx context.Context, in *GetFilerConfigurationRequest) (*GetFilerConfigurationResponse, error)
	TraverseBfsMetadata(ctx context.Context, in *TraverseBfsMetadataRequest) (rpc.ServerStream[TraverseBfsMetadataResponse], error)
	SubscribeMetadata(ctx context.Context, in *SubscribeMetadataRequest) (rpc.ServerStream[SubscribeMetadataResponse], error)
	SubscribeLocalMetadata(ctx context.Context, in *SubscribeMetadataRequest) (rpc.ServerStream[SubscribeMetadataResponse], error)
	// List the metadata subscribers currently connected to this filer
	// (FUSE mounts, S3, filer.sync, peer filers, ...).
	ListMetadataSubscribers(ctx context.Context, in *ListMetadataSubscribersRequest) (*ListMetadataSubscribersResponse, error)
	KvGet(ctx context.Context, in *KvGetRequest) (*KvGetResponse, error)
	KvPut(ctx context.Context, in *KvPutRequest) (*KvPutResponse, error)
	CacheRemoteObjectToLocalCluster(ctx context.Context, in *CacheRemoteObjectToLocalClusterRequest) (*CacheRemoteObjectToLocalClusterResponse, error)
	DistributedLock(ctx context.Context, in *LockRequest) (*LockResponse, error)
	DistributedUnlock(ctx context.Context, in *UnlockRequest) (*UnlockResponse, error)
	FindLockOwner(ctx context.Context, in *FindLockOwnerRequest) (*FindLockOwnerResponse, error)
	// distributed lock management internal use only
	TransferLocks(ctx context.Context, in *TransferLocksRequest) (*TransferLocksResponse, error)
	ReplicateLock(ctx context.Context, in *ReplicateLockRequest) (*ReplicateLockResponse, error)
	// Peer chunk sharing — tier 1: mount-server registry.
	// See design-s3-mount-peer-chunk-sharing.md for details.
	MountRegister(ctx context.Context, in *MountRegisterRequest) (*MountRegisterResponse, error)
	MountList(ctx context.Context, in *MountListRequest) (*MountListResponse, error)
}

// Server-side stream seams — the grpc-free halves the filer engine uses: a
// server-streaming RPC pushes responses with Send; the bidi RPC also reads
// requests with Recv. Context ends with the stream (peer disconnect included).

// HanzoFiler_ListEntriesServer is the server side of the ListEntries server-stream.
type HanzoFiler_ListEntriesServer interface {
	Send(*ListEntriesResponse) error
	Context() context.Context
}

// HanzoFiler_StreamRenameEntryServer is the server side of the StreamRenameEntry server-stream.
type HanzoFiler_StreamRenameEntryServer interface {
	Send(*StreamRenameEntryResponse) error
	Context() context.Context
}

// HanzoFiler_TraverseBfsMetadataServer is the server side of the TraverseBfsMetadata server-stream.
type HanzoFiler_TraverseBfsMetadataServer interface {
	Send(*TraverseBfsMetadataResponse) error
	Context() context.Context
}

// HanzoFiler_SubscribeMetadataServer is the server side of the SubscribeMetadata server-stream.
type HanzoFiler_SubscribeMetadataServer interface {
	Send(*SubscribeMetadataResponse) error
	Context() context.Context
}

// HanzoFiler_SubscribeLocalMetadataServer is the server side of the SubscribeLocalMetadata server-stream.
type HanzoFiler_SubscribeLocalMetadataServer interface {
	Send(*SubscribeMetadataResponse) error
	Context() context.Context
}

// HanzoFiler_StreamMutateEntryServer is the server side of the StreamMutateEntry bidi-stream.
type HanzoFiler_StreamMutateEntryServer interface {
	Send(*StreamMutateEntryResponse) error
	Recv() (*StreamMutateEntryRequest, error)
	Context() context.Context
}

// HanzoFilerServer is the server API for HanzoFiler service: the plain method
// set the engine implements and the ZAP server backend dispatches to.
type HanzoFilerServer interface {
	LookupDirectoryEntry(context.Context, *LookupDirectoryEntryRequest) (*LookupDirectoryEntryResponse, error)
	ListEntries(*ListEntriesRequest, HanzoFiler_ListEntriesServer) error
	CreateEntry(context.Context, *CreateEntryRequest) (*CreateEntryResponse, error)
	UpdateEntry(context.Context, *UpdateEntryRequest) (*UpdateEntryResponse, error)
	TouchAccessTime(context.Context, *TouchAccessTimeRequest) (*TouchAccessTimeResponse, error)
	AppendToEntry(context.Context, *AppendToEntryRequest) (*AppendToEntryResponse, error)
	DeleteEntry(context.Context, *DeleteEntryRequest) (*DeleteEntryResponse, error)
	ObjectTransaction(context.Context, *ObjectTransactionRequest) (*ObjectTransactionResponse, error)
	ObjectTransactionBatch(context.Context, *ObjectTransactionBatchRequest) (*ObjectTransactionBatchResponse, error)
	PosixLock(context.Context, *PosixLockRequest) (*PosixLockResponse, error)
	AtomicRenameEntry(context.Context, *AtomicRenameEntryRequest) (*AtomicRenameEntryResponse, error)
	StreamRenameEntry(*StreamRenameEntryRequest, HanzoFiler_StreamRenameEntryServer) error
	StreamMutateEntry(HanzoFiler_StreamMutateEntryServer) error
	AssignVolume(context.Context, *AssignVolumeRequest) (*AssignVolumeResponse, error)
	LookupVolume(context.Context, *LookupVolumeRequest) (*LookupVolumeResponse, error)
	CollectionList(context.Context, *CollectionListRequest) (*CollectionListResponse, error)
	DeleteCollection(context.Context, *DeleteCollectionRequest) (*DeleteCollectionResponse, error)
	Statistics(context.Context, *StatisticsRequest) (*StatisticsResponse, error)
	Ping(context.Context, *PingRequest) (*PingResponse, error)
	GetFilerConfiguration(context.Context, *GetFilerConfigurationRequest) (*GetFilerConfigurationResponse, error)
	TraverseBfsMetadata(*TraverseBfsMetadataRequest, HanzoFiler_TraverseBfsMetadataServer) error
	SubscribeMetadata(*SubscribeMetadataRequest, HanzoFiler_SubscribeMetadataServer) error
	SubscribeLocalMetadata(*SubscribeMetadataRequest, HanzoFiler_SubscribeLocalMetadataServer) error
	// List the metadata subscribers currently connected to this filer
	// (FUSE mounts, S3, filer.sync, peer filers, ...).
	ListMetadataSubscribers(context.Context, *ListMetadataSubscribersRequest) (*ListMetadataSubscribersResponse, error)
	KvGet(context.Context, *KvGetRequest) (*KvGetResponse, error)
	KvPut(context.Context, *KvPutRequest) (*KvPutResponse, error)
	CacheRemoteObjectToLocalCluster(context.Context, *CacheRemoteObjectToLocalClusterRequest) (*CacheRemoteObjectToLocalClusterResponse, error)
	DistributedLock(context.Context, *LockRequest) (*LockResponse, error)
	DistributedUnlock(context.Context, *UnlockRequest) (*UnlockResponse, error)
	FindLockOwner(context.Context, *FindLockOwnerRequest) (*FindLockOwnerResponse, error)
	// distributed lock management internal use only
	TransferLocks(context.Context, *TransferLocksRequest) (*TransferLocksResponse, error)
	ReplicateLock(context.Context, *ReplicateLockRequest) (*ReplicateLockResponse, error)
	// Peer chunk sharing — tier 1: mount-server registry.
	// See design-s3-mount-peer-chunk-sharing.md for details.
	MountRegister(context.Context, *MountRegisterRequest) (*MountRegisterResponse, error)
	MountList(context.Context, *MountListRequest) (*MountListResponse, error)
}

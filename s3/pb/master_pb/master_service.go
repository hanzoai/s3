// Hanzo master service contracts (transport-free; rides zap-proto.io/go via s3/wire/master).

package master_pb

import (
	context "context"
	errors "errors"

	"hanzo.ai/s3/s3/pb/rpc"
)

// HanzoClient is the client API for the Hanzo (master) service. Unary RPCs
// return the response; the three streaming RPCs are bidirectional and return an
// rpc.BidiStream seam written with Send and read with Recv (CloseSend to
// half-close the send side).
type HanzoClient interface {
	SendHeartbeat(ctx context.Context) (rpc.BidiStream[Heartbeat, HeartbeatResponse], error)
	KeepConnected(ctx context.Context) (rpc.BidiStream[KeepConnectedRequest, KeepConnectedResponse], error)
	LookupVolume(ctx context.Context, in *LookupVolumeRequest) (*LookupVolumeResponse, error)
	Assign(ctx context.Context, in *AssignRequest) (*AssignResponse, error)
	StreamAssign(ctx context.Context) (rpc.BidiStream[AssignRequest, AssignResponse], error)
	Statistics(ctx context.Context, in *StatisticsRequest) (*StatisticsResponse, error)
	CollectionList(ctx context.Context, in *CollectionListRequest) (*CollectionListResponse, error)
	CollectionDelete(ctx context.Context, in *CollectionDeleteRequest) (*CollectionDeleteResponse, error)
	VolumeList(ctx context.Context, in *VolumeListRequest) (*VolumeListResponse, error)
	LookupEcVolume(ctx context.Context, in *LookupEcVolumeRequest) (*LookupEcVolumeResponse, error)
	VacuumVolume(ctx context.Context, in *VacuumVolumeRequest) (*VacuumVolumeResponse, error)
	DisableVacuum(ctx context.Context, in *DisableVacuumRequest) (*DisableVacuumResponse, error)
	EnableVacuum(ctx context.Context, in *EnableVacuumRequest) (*EnableVacuumResponse, error)
	VolumeMarkReadonly(ctx context.Context, in *VolumeMarkReadonlyRequest) (*VolumeMarkReadonlyResponse, error)
	GetMasterConfiguration(ctx context.Context, in *GetMasterConfigurationRequest) (*GetMasterConfigurationResponse, error)
	ListClusterNodes(ctx context.Context, in *ListClusterNodesRequest) (*ListClusterNodesResponse, error)
	LeaseAdminToken(ctx context.Context, in *LeaseAdminTokenRequest) (*LeaseAdminTokenResponse, error)
	ReleaseAdminToken(ctx context.Context, in *ReleaseAdminTokenRequest) (*ReleaseAdminTokenResponse, error)
	Ping(ctx context.Context, in *PingRequest) (*PingResponse, error)
	RaftListClusterServers(ctx context.Context, in *RaftListClusterServersRequest) (*RaftListClusterServersResponse, error)
	RaftAddServer(ctx context.Context, in *RaftAddServerRequest) (*RaftAddServerResponse, error)
	RaftRemoveServer(ctx context.Context, in *RaftRemoveServerRequest) (*RaftRemoveServerResponse, error)
	RaftLeadershipTransfer(ctx context.Context, in *RaftLeadershipTransferRequest) (*RaftLeadershipTransferResponse, error)
	VolumeGrow(ctx context.Context, in *VolumeGrowRequest) (*VolumeGrowResponse, error)
}

// Server-side bidi-stream seams — the grpc-free halves the master engine uses.
// Each reads requests with Recv (io.EOF on client half-close) and ships
// responses with Send; Context ends with the stream (peer disconnect included).

// Hanzo_SendHeartbeatServer is the server side of the SendHeartbeat bidi-stream.
type Hanzo_SendHeartbeatServer interface {
	Send(*HeartbeatResponse) error
	Recv() (*Heartbeat, error)
	Context() context.Context
}

// Hanzo_KeepConnectedServer is the server side of the KeepConnected bidi-stream.
type Hanzo_KeepConnectedServer interface {
	Send(*KeepConnectedResponse) error
	Recv() (*KeepConnectedRequest, error)
	Context() context.Context
}

// Hanzo_StreamAssignServer is the server side of the StreamAssign bidi-stream.
type Hanzo_StreamAssignServer interface {
	Send(*AssignResponse) error
	Recv() (*AssignRequest, error)
	Context() context.Context
}

// HanzoServer is the server API for the Hanzo (master) service: the plain method
// set the engine implements and the ZAP servers (wire + masterstream) dispatch
// to.
type HanzoServer interface {
	SendHeartbeat(Hanzo_SendHeartbeatServer) error
	KeepConnected(Hanzo_KeepConnectedServer) error
	LookupVolume(context.Context, *LookupVolumeRequest) (*LookupVolumeResponse, error)
	Assign(context.Context, *AssignRequest) (*AssignResponse, error)
	StreamAssign(Hanzo_StreamAssignServer) error
	Statistics(context.Context, *StatisticsRequest) (*StatisticsResponse, error)
	CollectionList(context.Context, *CollectionListRequest) (*CollectionListResponse, error)
	CollectionDelete(context.Context, *CollectionDeleteRequest) (*CollectionDeleteResponse, error)
	VolumeList(context.Context, *VolumeListRequest) (*VolumeListResponse, error)
	LookupEcVolume(context.Context, *LookupEcVolumeRequest) (*LookupEcVolumeResponse, error)
	VacuumVolume(context.Context, *VacuumVolumeRequest) (*VacuumVolumeResponse, error)
	DisableVacuum(context.Context, *DisableVacuumRequest) (*DisableVacuumResponse, error)
	EnableVacuum(context.Context, *EnableVacuumRequest) (*EnableVacuumResponse, error)
	VolumeMarkReadonly(context.Context, *VolumeMarkReadonlyRequest) (*VolumeMarkReadonlyResponse, error)
	GetMasterConfiguration(context.Context, *GetMasterConfigurationRequest) (*GetMasterConfigurationResponse, error)
	ListClusterNodes(context.Context, *ListClusterNodesRequest) (*ListClusterNodesResponse, error)
	LeaseAdminToken(context.Context, *LeaseAdminTokenRequest) (*LeaseAdminTokenResponse, error)
	ReleaseAdminToken(context.Context, *ReleaseAdminTokenRequest) (*ReleaseAdminTokenResponse, error)
	Ping(context.Context, *PingRequest) (*PingResponse, error)
	RaftListClusterServers(context.Context, *RaftListClusterServersRequest) (*RaftListClusterServersResponse, error)
	RaftAddServer(context.Context, *RaftAddServerRequest) (*RaftAddServerResponse, error)
	RaftRemoveServer(context.Context, *RaftRemoveServerRequest) (*RaftRemoveServerResponse, error)
	RaftLeadershipTransfer(context.Context, *RaftLeadershipTransferRequest) (*RaftLeadershipTransferResponse, error)
	VolumeGrow(context.Context, *VolumeGrowRequest) (*VolumeGrowResponse, error)
}

// errUnimplemented is returned by every UnimplementedHanzoServer method. The
// de-grpc'd seam has no grpc/status, so this is a plain stdlib error rather than
// status.Errorf(codes.Unimplemented, ...).
var errUnimplemented = errors.New("master_pb: method not implemented")

// UnimplementedHanzoServer is a no-op HanzoServer whose every method returns
// errUnimplemented. Embed it in a partial implementation (e.g. a test fake or a
// server that only answers a subset of RPCs) so only the methods that matter are
// overridden — the de-grpc'd analogue of the generated mustEmbedUnimplemented
// helper, but without the grpc dependency or the forced-embed contract.
type UnimplementedHanzoServer struct{}

func (UnimplementedHanzoServer) SendHeartbeat(Hanzo_SendHeartbeatServer) error {
	return errUnimplemented
}
func (UnimplementedHanzoServer) KeepConnected(Hanzo_KeepConnectedServer) error {
	return errUnimplemented
}
func (UnimplementedHanzoServer) StreamAssign(Hanzo_StreamAssignServer) error {
	return errUnimplemented
}
func (UnimplementedHanzoServer) LookupVolume(context.Context, *LookupVolumeRequest) (*LookupVolumeResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) Assign(context.Context, *AssignRequest) (*AssignResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) Statistics(context.Context, *StatisticsRequest) (*StatisticsResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) CollectionList(context.Context, *CollectionListRequest) (*CollectionListResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) CollectionDelete(context.Context, *CollectionDeleteRequest) (*CollectionDeleteResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) VolumeList(context.Context, *VolumeListRequest) (*VolumeListResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) LookupEcVolume(context.Context, *LookupEcVolumeRequest) (*LookupEcVolumeResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) VacuumVolume(context.Context, *VacuumVolumeRequest) (*VacuumVolumeResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) DisableVacuum(context.Context, *DisableVacuumRequest) (*DisableVacuumResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) EnableVacuum(context.Context, *EnableVacuumRequest) (*EnableVacuumResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) VolumeMarkReadonly(context.Context, *VolumeMarkReadonlyRequest) (*VolumeMarkReadonlyResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) GetMasterConfiguration(context.Context, *GetMasterConfigurationRequest) (*GetMasterConfigurationResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) ListClusterNodes(context.Context, *ListClusterNodesRequest) (*ListClusterNodesResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) LeaseAdminToken(context.Context, *LeaseAdminTokenRequest) (*LeaseAdminTokenResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) ReleaseAdminToken(context.Context, *ReleaseAdminTokenRequest) (*ReleaseAdminTokenResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) Ping(context.Context, *PingRequest) (*PingResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) RaftListClusterServers(context.Context, *RaftListClusterServersRequest) (*RaftListClusterServersResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) RaftAddServer(context.Context, *RaftAddServerRequest) (*RaftAddServerResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) RaftRemoveServer(context.Context, *RaftRemoveServerRequest) (*RaftRemoveServerResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) RaftLeadershipTransfer(context.Context, *RaftLeadershipTransferRequest) (*RaftLeadershipTransferResponse, error) {
	return nil, errUnimplemented
}
func (UnimplementedHanzoServer) VolumeGrow(context.Context, *VolumeGrowRequest) (*VolumeGrowResponse, error) {
	return nil, errUnimplemented
}

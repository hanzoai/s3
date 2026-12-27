package s3server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/s3/s3/cluster/maintenance"
	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/telemetry"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb"

	"github.com/gorilla/mux"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/security"
	"hanzo.ai/s3/s3/sequence"
	"hanzo.ai/s3/s3/shell"
	"hanzo.ai/s3/s3/topology"
	"hanzo.ai/s3/s3/util"
	util_http "hanzo.ai/s3/s3/util/http"
	"hanzo.ai/s3/s3/util/version"
	"hanzo.ai/s3/s3/wdclient"
)

const (
	SequencerType        = "master.sequencer.type"
	SequencerSnowflakeId = "master.sequencer.sequencer_snowflake_id"
)

type MasterOption struct {
	Master                     pb.ServerAddress
	MetaFolder                 string
	VolumeSizeLimitMB          uint32
	VolumePreallocate          bool
	MaxParallelVacuumPerServer int
	// PulseSeconds            int
	DefaultReplicaPlacement string
	GarbageThreshold        float64
	WhiteList               []string
	DisableHttp             bool
	MetricsAddress          string
	MetricsIntervalSec      int
	IsFollower              bool
	TelemetryUrl            string
	TelemetryEnabled        bool
	VolumeGrowthDisabled    bool
}

type MasterServer struct {
	// volumeServerLock orders the heartbeat streams that add and remove a
	// volume server.
	volumeServerLock sync.Mutex

	option *MasterOption
	guard  *security.Guard

	preallocateSize int64

	Topo                    *topology.Topology
	vg                      *topology.VolumeGrowth
	volumeGrowthRequestChan chan *topology.VolumeGrowRequest

	// notifying clients
	clientChansLock sync.RWMutex
	clientChans     map[string]chan *master_pb.KeepConnectedResponse

	grpcDialOption pb.DialOption

	topologyIdGenLock sync.Mutex

	// coordinatorPeers is the writer-eligible master set the Coordinator pins the
	// writer over. Seeded from -peers and kept live by OnPeerUpdate.
	coordinatorPeersLock sync.Mutex
	coordinatorPeers     map[string]pb.ServerAddress
	// configuredPeers are the masters named by -peers. They stay in
	// coordinatorPeers while down, so one that comes back is counted again.
	configuredPeers []pb.ServerAddress

	MasterClient *wdclient.MasterClient

	adminLocks *AdminLocks

	Cluster *cluster.Cluster

	LockRingManager *cluster.LockRingManager

	// telemetry
	telemetryCollector *telemetry.Collector
}

func NewMasterServer(r *mux.Router, option *MasterOption, peers map[string]pb.ServerAddress) *MasterServer {

	v := util.GetViper()
	signingKey := v.GetString("jwt.signing.key")
	v.SetDefault("jwt.signing.expires_after_seconds", 10)
	expiresAfterSec := v.GetInt("jwt.signing.expires_after_seconds")

	readSigningKey := v.GetString("jwt.signing.read.key")
	v.SetDefault("jwt.signing.read.expires_after_seconds", 60)
	readExpiresAfterSec := v.GetInt("jwt.signing.read.expires_after_seconds")

	v.SetDefault("master.replication.treat_replication_as_minimums", false)
	replicationAsMin := v.GetBool("master.replication.treat_replication_as_minimums")

	v.SetDefault("master.volume_growth.copy_1", topology.VolumeGrowStrategy.Copy1Count)
	v.SetDefault("master.volume_growth.copy_2", topology.VolumeGrowStrategy.Copy2Count)
	v.SetDefault("master.volume_growth.copy_3", topology.VolumeGrowStrategy.Copy3Count)
	v.SetDefault("master.volume_growth.copy_other", topology.VolumeGrowStrategy.CopyOtherCount)
	v.SetDefault("master.volume_growth.threshold", topology.VolumeGrowStrategy.Threshold)
	v.SetDefault("master.volume_growth.disable", false)
	option.VolumeGrowthDisabled = v.GetBool("master.volume_growth.disable")

	topology.VolumeGrowStrategy.Copy1Count = v.GetUint32("master.volume_growth.copy_1")
	topology.VolumeGrowStrategy.Copy2Count = v.GetUint32("master.volume_growth.copy_2")
	topology.VolumeGrowStrategy.Copy3Count = v.GetUint32("master.volume_growth.copy_3")
	topology.VolumeGrowStrategy.CopyOtherCount = v.GetUint32("master.volume_growth.copy_other")
	topology.VolumeGrowStrategy.Threshold = v.GetFloat64("master.volume_growth.threshold")
	whiteList := util.StringSplit(v.GetString("guard.white_list"), ",")

	var preallocateSize int64
	if option.VolumePreallocate {
		preallocateSize = int64(option.VolumeSizeLimitMB) * (1 << 20)
	}

	grpcDialOption := security.LoadClientTLS(v, "grpc.master")
	ms := &MasterServer{
		option:                  option,
		preallocateSize:         preallocateSize,
		volumeGrowthRequestChan: make(chan *topology.VolumeGrowRequest, 1<<6),
		clientChans:             make(map[string]chan *master_pb.KeepConnectedResponse),
		grpcDialOption:          grpcDialOption,
		coordinatorPeers:        make(map[string]pb.ServerAddress, len(peers)),
		MasterClient:            wdclient.NewMasterClient(grpcDialOption, "", cluster.MasterType, option.Master, "", "", *pb.NewServiceDiscoveryFromMap(peers)),
		adminLocks:              NewAdminLocks(),
		Cluster:                 cluster.NewCluster(),
	}
	for name, addr := range peers {
		ms.coordinatorPeers[name] = addr
		ms.configuredPeers = append(ms.configuredPeers, addr)
	}

	ms.LockRingManager = cluster.NewLockRingManager(ms.broadcastToClients)

	ms.MasterClient.SetOnPeerUpdateFn(ms.OnPeerUpdate)

	seq := ms.createSequencer(option)
	if nil == seq {
		glog.Fatalf("create sequencer failed.")
	}
	ms.Topo = topology.NewTopology("topo", seq, uint64(ms.option.VolumeSizeLimitMB)*1024*1024, 5, replicationAsMin)
	ms.vg = topology.NewDefaultVolumeGrowth()
	glog.V(0).Infoln("Volume Size Limit is", ms.option.VolumeSizeLimitMB, "MB")

	// Initialize telemetry after topology is created
	if option.TelemetryEnabled && option.TelemetryUrl != "" {
		telemetryClient := telemetry.NewClientWithOption(option.TelemetryUrl, option.TelemetryEnabled, ms.grpcDialOption)
		ms.telemetryCollector = telemetry.NewCollector(telemetryClient, ms.Topo, ms.Cluster)
		ms.telemetryCollector.SetMasterServer(ms)

		// Set version and OS information
		ms.telemetryCollector.SetVersion(version.VERSION_NUMBER)
		ms.telemetryCollector.SetOS(runtime.GOOS + "/" + runtime.GOARCH)

		// Start periodic telemetry collection (every 24 hours)
		ms.telemetryCollector.StartPeriodicCollection(24 * time.Hour)
	}

	ms.guard = security.NewGuard(append(ms.option.WhiteList, whiteList...), signingKey, expiresAfterSec, readSigningKey, readExpiresAfterSec)

	handleStaticResources2(r)
	r.HandleFunc("/healthz", requestIDMiddleware(ms.healthzHandler)).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/readyz", requestIDMiddleware(ms.readyzHandler)).Methods(http.MethodGet, http.MethodHead)
	r.HandleFunc("/", ms.proxyToLeader(requestIDMiddleware(ms.uiStatusHandler)))
	r.HandleFunc("/ui/index.html", requestIDMiddleware(ms.uiStatusHandler))
	if !ms.option.DisableHttp {
		r.HandleFunc("/dir/assign", ms.proxyFenced(ms.requireLease, ms.guard.WhiteList(requestIDMiddleware(ms.dirAssignHandler))))
		r.HandleFunc("/dir/lookup", ms.guard.WhiteList(requestIDMiddleware(ms.dirLookupHandler)))
		r.HandleFunc("/dir/status", ms.proxyToLeader(ms.guard.WhiteList(requestIDMiddleware(ms.dirStatusHandler))))
		r.HandleFunc("/col/delete", ms.proxyWriteToLeader(ms.guard.WhiteList(requestIDMiddleware(ms.collectionDeleteHandler))))
		r.HandleFunc("/vol/grow", ms.proxyWriteToLeader(ms.guard.WhiteList(requestIDMiddleware(ms.volumeGrowHandler))))
		r.HandleFunc("/vol/status", ms.proxyToLeader(ms.guard.WhiteList(requestIDMiddleware(ms.volumeStatusHandler))))
		r.HandleFunc("/vol/vacuum", ms.proxyWriteToLeader(ms.guard.WhiteList(requestIDMiddleware(ms.volumeVacuumHandler))))
		r.HandleFunc("/submit", ms.guard.WhiteList(requestIDMiddleware(ms.submitFromMasterServerHandler)))
		r.HandleFunc("/collection/info", ms.guard.WhiteList(requestIDMiddleware(ms.collectionInfoHandler)))
		/*
			r.HandleFunc("/stats/health", ms.guard.WhiteList(statsHealthHandler))
			r.HandleFunc("/stats/counter", ms.guard.WhiteList(statsCounterHandler))
			r.HandleFunc("/stats/memory", ms.guard.WhiteList(statsMemoryHandler))
		*/
		r.HandleFunc("/{fileId}", requestIDMiddleware(ms.redirectHandler))
	}

	ms.Topo.SetAdminServerConnectedFunc(ms.isAdminServerConnectedFunc)
	ms.Topo.StartRefreshWritableVolumes(
		ms.grpcDialOption,
		ms.option.GarbageThreshold,
		ms.option.MaxParallelVacuumPerServer,
		topology.VolumeGrowStrategy.Threshold,
		ms.preallocateSize,
	)

	ms.ProcessGrowRequest()

	if !option.IsFollower {
		ms.startAdminScripts()
	}

	stats.MasterStartTimeSeconds.Set(float64(time.Now().Unix()))
	return ms
}

func (ms *MasterServer) healthzHandler(w http.ResponseWriter, r *http.Request) {
	// Liveness: process is alive. Keep this fast and simple.
	w.WriteHeader(http.StatusOK)
}

func (ms *MasterServer) readyzHandler(w http.ResponseWriter, r *http.Request) {
	// Readiness: check we can serve traffic.
	leader, err := ms.Topo.Writer()
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if ms.option.Master.Equals(leader) {
		isLocked, err := ms.Topo.IsChildLocked()
		if err != nil {
			glog.Errorf("readyzHandler: %+v", err)
		}
		if isLocked {
			w.WriteHeader(http.StatusLocked)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// ConfigureCoordinator installs the cluster membership on the Coordinator so the
// pinned writer is computed over the real peer set, and ensures the cluster
// TopologyId exists. It replaces the raft SetRaftServer wiring: there is no
// raft server, no leader-change listener and no election — the writer is a pure
// function of membership.
func (ms *MasterServer) ConfigureCoordinator(self pb.ServerAddress, peers map[string]pb.ServerAddress) {
	members := make([]pb.ServerAddress, 0, len(peers))
	for _, p := range peers {
		members = append(members, p)
	}
	ms.Topo.Coordinator.SetMembers(self, members)
	if ms.Topo.IsWriter() {
		// Seed the warmup timestamp so IsWarmingUp() is active immediately for
		// the writer on startup; non-writers don't need warmup state.
		ms.Topo.SetLastLeaderChangeTime(time.Now())
		glog.V(0).Infof("master %s is the pinned writer", self)
	} else {
		glog.V(0).Infof("master %s defers to pinned writer %s", self, ms.Topo.Coordinator.Writer())
	}
	go ms.ensureTopologyId()
}

// StartCoordinator starts background lease reconciliation when the installed
// Coordinator supports active lifecycle management (e.g. QuasarCoordinator).
func (ms *MasterServer) StartCoordinator(ctx context.Context) {
	if ms.Topo == nil || ms.Topo.Coordinator == nil {
		return
	}
	if starter, ok := ms.Topo.Coordinator.(interface{ Start(context.Context) }); ok {
		starter.Start(ctx)
	}
}

// requireLease is what an assignment needs: this master holds the lease. The file id
// it hands out comes from a run already committed under that lease, so nothing is
// asked of the lease store for it.
func (ms *MasterServer) requireLease(context.Context) error {
	if !ms.Topo.IsWriter() {
		return topology.ErrNotWriter
	}
	return nil
}

// requireWriterAuthority verifies local writer status and, when backed by a
// linearizable Quasar authority, verifies the live epoch fence before allowing
// any protected master mutation.
func (ms *MasterServer) requireWriterAuthority(ctx context.Context) error {
	if !ms.Topo.IsWriter() {
		return topology.ErrNotWriter
	}
	if auth, ok := ms.Topo.Coordinator.(interface {
		AuthorizeProtectedMutation(context.Context) (uint64, error)
	}); ok {
		if _, err := auth.AuthorizeProtectedMutation(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ensureTopologyId mints the cluster identity through the Coordinator. Only the
// pinned writer generates it; others adopt it once observed. Idempotent.
func (ms *MasterServer) ensureTopologyId() {
	ms.topologyIdGenLock.Lock()
	defer ms.topologyIdGenLock.Unlock()
	if id, err := ms.Topo.Coordinator.EnsureTopologyId(); err != nil {
		glog.Errorf("ensureTopologyId: %v", err)
	} else if id != "" {
		glog.V(1).Infof("ensureTopologyId: %s", id)
	}
}

// proxyWriteToLeader fences mutating HTTP endpoints under the active writer
// authority. Unlike proxyToLeader (used for read/status views), it refuses to
// execute locally when no writer is available or when live Quasar epoch
// verification fails (returning 503 Service Unavailable).
func (ms *MasterServer) proxyWriteToLeader(f http.HandlerFunc) http.HandlerFunc {
	return ms.proxyFenced(ms.requireWriterAuthority, f)
}

func (ms *MasterServer) proxyFenced(require func(context.Context) error, f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ms.Topo.IsWriter() {
			if err := require(r.Context()); err != nil {
				writeJsonError(w, r, http.StatusServiceUnavailable, err)
				return
			}
			f(w, r)
			return
		}

		writerAddr, _ := ms.Topo.MaybeWriter()
		writerLeaderAddr := writerAddr.ToHttpAddress()
		if writerLeaderAddr == "" {
			writeJsonError(w, r, http.StatusServiceUnavailable, topology.ErrNotWriter)
			return
		}

		scheme := util_http.GetGlobalHttpClient().GetHttpScheme()
		targetUrl, err := url.Parse(scheme + "://" + writerLeaderAddr)
		if err != nil {
			writeJsonError(w, r, http.StatusInternalServerError,
				fmt.Errorf("Leader URL %s://%s Parse Error: %v", scheme, writerLeaderAddr, err))
			return
		}
		glog.V(4).Infoln("proxying write to leader", writerLeaderAddr, "using", scheme)
		proxy := httputil.NewSingleHostReverseProxy(targetUrl)
		proxy.Transport = util_http.GetGlobalHttpClient().GetClientTransport()
		proxy.ServeHTTP(w, r)
	}
}

func (ms *MasterServer) proxyToLeader(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ms.Topo.IsWriter() {
			f(w, r)
			return
		}

		// proxy to the pinned writer
		writerAddr, _ := ms.Topo.MaybeWriter()
		writerLeaderAddr := writerAddr.ToHttpAddress()
		if writerLeaderAddr == "" {
			f(w, r)
			return
		}

		// determine the scheme based on HTTPS client configuration
		scheme := util_http.GetGlobalHttpClient().GetHttpScheme()

		targetUrl, err := url.Parse(scheme + "://" + writerLeaderAddr)
		if err != nil {
			writeJsonError(w, r, http.StatusInternalServerError,
				fmt.Errorf("Leader URL %s://%s Parse Error: %v", scheme, writerLeaderAddr, err))
			return
		}

		// proxy to leader
		glog.V(4).Infoln("proxying to leader", writerLeaderAddr, "using", scheme)
		proxy := httputil.NewSingleHostReverseProxy(targetUrl)
		proxy.Transport = util_http.GetGlobalHttpClient().GetClientTransport()
		proxy.ServeHTTP(w, r)
	}
}

func (ms *MasterServer) isAdminServerConnectedFunc() bool {
	if ms == nil || ms.adminLocks == nil {
		return false
	}
	_, _, isLocked := ms.adminLocks.isLocked(cluster.AdminServerPresenceLockName)
	return isLocked
}

func (ms *MasterServer) startAdminScripts() {
	v := util.GetViper()
	adminScripts := v.GetString("master.maintenance.scripts")
	if adminScripts == "" {
		return
	}
	glog.V(0).Infof("adminScripts: %v", adminScripts)

	sleepMinutes := v.GetFloat64("master.maintenance.sleep_minutes")
	if sleepMinutes <= 0 {
		sleepMinutes = float64(maintenance.DefaultMaintenanceSleepMinutes)
	}

	scriptLines := strings.Split(adminScripts, "\n")
	if !strings.Contains(adminScripts, "lock") {
		scriptLines = append(append([]string{}, "lock"), scriptLines...)
		scriptLines = append(scriptLines, "unlock")
	}

	masterAddress := string(ms.option.Master)

	var shellOptions shell.ShellOptions
	shellOptions.GrpcDialOption = security.LoadClientTLS(v, "grpc.master")
	shellOptions.Masters = &masterAddress

	shellOptions.Directory = "/"
	emptyFilerGroup := ""
	shellOptions.FilerGroup = &emptyFilerGroup

	commandEnv := shell.NewCommandEnv(&shellOptions)

	reg, _ := regexp.Compile(`'.*?'|".*?"|\S+`)

	go commandEnv.MasterClient.KeepConnectedToMaster(context.Background())

	go func() {
		for {
			time.Sleep(time.Duration(sleepMinutes) * time.Minute)
			if ms.Topo.IsWriter() && ms.MasterClient.GetMaster(context.Background()) != "" {
				if ms.isAdminServerConnectedFunc() {
					glog.V(1).Infof("Skipping master maintenance scripts because admin server is connected")
					continue
				}
				shellOptions.FilerAddress = ms.GetOneFiler(cluster.FilerGroupName(*shellOptions.FilerGroup))
				if shellOptions.FilerAddress == "" {
					continue
				}
				for _, line := range scriptLines {
					for _, c := range strings.Split(line, ";") {
						processEachCmd(reg, c, commandEnv)
					}
				}
			}
		}
	}()
}

func processEachCmd(reg *regexp.Regexp, line string, commandEnv *shell.CommandEnv) {
	cmds := reg.FindAllString(line, -1)
	if len(cmds) == 0 {
		return
	}
	args := make([]string, len(cmds[1:]))
	for i := range args {
		args[i] = strings.Trim(string(cmds[1+i]), "\"'")
	}
	cmd := cmds[0]

	for _, c := range shell.Commands {
		if c.Name() == cmd {
			if c.HasTag(shell.ResourceHeavy) {
				glog.Warningf("%s is resource heavy and should not run on master", cmd)
				continue
			}
			glog.V(0).Infof("executing: %s %v", cmd, args)
			if err := c.Do(args, commandEnv, os.Stdout); err != nil {
				glog.V(0).Infof("error: %v", err)
			}
		}
	}
}

func (ms *MasterServer) createSequencer(option *MasterOption) sequence.Sequencer {
	var seq sequence.Sequencer
	v := util.GetViper()
	seqType := strings.ToLower(v.GetString(SequencerType))
	glog.V(1).Infof("[%s] : [%s]", SequencerType, seqType)
	switch strings.ToLower(seqType) {
	case "snowflake":
		var err error
		snowflakeId := v.GetInt(SequencerSnowflakeId)
		seq, err = sequence.NewSnowflakeSequencer(string(option.Master), snowflakeId)
		if err != nil {
			glog.Error(err)
			seq = nil
		}
	case "raft":
		fallthrough
	default:
		seq = sequence.NewMemorySequencer()
	}
	return seq
}

// OnPeerUpdate keeps the Coordinator's writer-eligible universe in sync with the
// cluster's join/leave notifications: a joining master is added; a departing one
// is dropped only after it fails a liveness probe, so a transient blip does not
// evict it, and never if -peers names it: its return may be announced to no one
// here, and publishLiveMembers leaves it out while it is down. It then republishes the LIVE membership so the pinned writer is
// recomputed. Peer-leave notifications are disseminated BY the writer, so this
// path alone cannot notice the writer's OWN death — ReconcileWriterMembership is
// the independent per-master detector that closes that gap.
func (ms *MasterServer) OnPeerUpdate(update *master_pb.ClusterNodeUpdate, startFrom time.Time) {
	if update.NodeType != cluster.MasterType {
		return
	}
	glog.V(4).Infof("OnPeerUpdate: %+v", update)

	peerAddress := pb.ServerAddress(update.Address)
	if update.IsAdd {
		ms.coordinatorPeersLock.Lock()
		ms.coordinatorPeers[string(peerAddress)] = peerAddress
		ms.coordinatorPeersLock.Unlock()
	} else if !ms.isConfiguredPeer(peerAddress) && !ms.pingMaster(peerAddress) {
		ms.coordinatorPeersLock.Lock()
		delete(ms.coordinatorPeers, string(peerAddress))
		ms.coordinatorPeersLock.Unlock()
		glog.V(0).Infof("master %s unreachable; dropped from writer-eligible set", peerAddress)
	}
	ms.publishLiveMembers()
}

func (ms *MasterServer) isConfiguredPeer(peer pb.ServerAddress) bool {
	return slices.ContainsFunc(ms.configuredPeers, peer.Equals)
}

const (
	// writerReconcileInterval is how often each master re-probes the live master
	// set and republishes the pinned writer. Short enough that a writer crash is
	// noticed within a couple of seconds (the leaderless analogue of a raft
	// election timeout), long enough to be negligible probe traffic for the
	// handful of masters a cluster runs.
	writerReconcileInterval = 2 * time.Second
	// masterProbeTimeout bounds a single peer liveness probe so one unreachable
	// master cannot stall the reconcile sweep.
	masterProbeTimeout = 2 * time.Second
)

// pingMaster reports whether peer answers a master Ping over its native ZAP
// transport, honoring the same (PQ-)TLS every other master-to-master link uses
// (pb.WithMasterClient / DialMasterZapAddr) — a raw plaintext probe would
// false-negative under grpc.master mTLS and split-brain the writer. This is the
// one liveness check shared by OnPeerUpdate and the writer reconciler.
func (ms *MasterServer) pingMaster(peer pb.ServerAddress) bool {
	ctx, cancel := context.WithTimeout(context.Background(), masterProbeTimeout)
	defer cancel()
	err := pb.WithMasterClient(ctx, false, peer, ms.grpcDialOption, false, func(client master_pb.HanzoClient) error {
		_, e := client.Ping(ctx, &master_pb.PingRequest{})
		return e
	})
	return err == nil
}

// publishLiveMembers probes every writer-eligible peer and pins the writer over
// the LIVE subset only (self is always live). Because every master probes
// directly, all survivors converge on the same live set and deterministically
// re-pin the lowest live address — no election, and crucially even when the dead
// peer is the writer itself. It is the single membership-publish path; SetMembers
// on the Coordinator is a pure function of this set.
func (ms *MasterServer) publishLiveMembers() {
	self := ms.option.Master
	ms.coordinatorPeersLock.Lock()
	universe := make([]pb.ServerAddress, 0, len(ms.coordinatorPeers))
	for _, p := range ms.coordinatorPeers {
		universe = append(universe, p)
	}
	ms.coordinatorPeersLock.Unlock()

	live := make([]pb.ServerAddress, 0, len(universe)+1)
	live = append(live, self)
	for _, p := range universe {
		if p == self {
			continue
		}
		if ms.pingMaster(p) {
			live = append(live, p)
		}
	}
	ms.Topo.Coordinator.SetMembers(self, live)
}

// ReconcileWriterMembership periodically republishes the live membership so the
// pinned writer tracks the live master set. This is the leaderless replacement
// for raft's heartbeat-driven leader failure detector: because peer-leave events
// flow through the writer, a dead writer would otherwise be invisible to its
// followers and no survivor would ever re-pin. Runs until ctx is cancelled.
func (ms *MasterServer) ReconcileWriterMembership(ctx context.Context) {
	ticker := time.NewTicker(writerReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ms.publishLiveMembers()
		}
	}
}

// Shutdown stops any active Coordinator (such as QuasarCoordinator) and flushes
// cleanly on interrupt.
func (ms *MasterServer) Shutdown() {
	if ms.Topo != nil && ms.Topo.Coordinator != nil {
		if stopper, ok := ms.Topo.Coordinator.(interface{ Stop() }); ok {
			stopper.Stop()
		}
	}
}

func (ms *MasterServer) Reload() {
	glog.V(0).Infoln("Reload master server...")

	util.LoadConfiguration("security", false)
	v := util.GetViper()
	ms.guard.UpdateWhiteList(append(ms.option.WhiteList,
		util.StringSplit(v.GetString("guard.white_list"), ",")...),
	)
	ms.guard.UpdateSigningKeys(
		v.GetString("jwt.signing.key"),
		v.GetInt("jwt.signing.expires_after_seconds"),
		v.GetString("jwt.signing.read.key"),
		v.GetInt("jwt.signing.read.expires_after_seconds"),
	)
}

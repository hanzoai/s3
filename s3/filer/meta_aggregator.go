package filer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/util"

	"google.golang.org/protobuf/proto"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/util/log_buffer"
)

type MetaAggregator struct {
	filer          *Filer
	self           pb.ServerAddress
	isLeader       bool
	grpcDialOption pb.DialOption
	MetaLogBuffer  *log_buffer.LogBuffer
	peerChans      map[pb.ServerAddress]chan struct{}
	peerChansLock  sync.Mutex
	peerWg         sync.WaitGroup
	stopped        bool
	replayTracker  *ReplayTracker
	// notifying clients
	ListenersLock  sync.Mutex
	ListenersWaits int64 // Atomic counter
	ListenersCond  *sync.Cond
}

// MetaAggregator only aggregates data "on the fly". The logs are not re-persisted to disk.
// The old data comes from what each LocalMetadata persisted on disk.
func NewMetaAggregator(filer *Filer, self pb.ServerAddress, grpcDialOption pb.DialOption) *MetaAggregator {
	t := &MetaAggregator{
		filer:          filer,
		self:           self,
		grpcDialOption: grpcDialOption,
		peerChans:      make(map[pb.ServerAddress]chan struct{}),
		replayTracker:  NewReplayTracker(),
	}
	t.ListenersCond = sync.NewCond(&t.ListenersLock)
	t.MetaLogBuffer = log_buffer.NewLogBuffer("aggr", LogFlushInterval, nil, nil, func() {
		if atomic.LoadInt64(&t.ListenersWaits) > 0 {
			t.ListenersCond.Broadcast()
		}
	})
	return t
}

func (ma *MetaAggregator) OnPeerUpdate(update *master_pb.ClusterNodeUpdate, startFrom time.Time) {
	ma.peerChansLock.Lock()
	defer ma.peerChansLock.Unlock()
	if ma.stopped {
		return
	}

	address := pb.ServerAddress(update.Address)
	existingKey, found := ma.findPeerKeyLocked(address)
	if update.IsAdd {
		// cancel previous subscription if any
		if found {
			close(ma.peerChans[existingKey])
			delete(ma.peerChans, existingKey)
		}
		stopChan := make(chan struct{})
		ma.peerChans[address] = stopChan
		ma.peerWg.Add(1)
		go func() {
			defer ma.peerWg.Done()
			ma.loopSubscribeToOneFiler(ma.filer, ma.self, address, startFrom, stopChan)
		}()
	} else {
		if found {
			close(ma.peerChans[existingKey])
			delete(ma.peerChans, existingKey)
		}
	}
}

// findPeerKeyLocked returns the existing map key matching address via Equals.
// Caller must hold ma.peerChansLock.
func (ma *MetaAggregator) findPeerKeyLocked(address pb.ServerAddress) (pb.ServerAddress, bool) {
	if _, ok := ma.peerChans[address]; ok {
		return address, true
	}
	for peer := range ma.peerChans {
		if peer.Equals(address) {
			return peer, true
		}
	}
	return "", false
}

// ReconcilePeers attaches replication subscriptions for any active peers in
// the snapshot that are not already tracked, without disrupting existing
// healthy streams. Called on master KeepConnected reconnect as defense-in-depth.
func (ma *MetaAggregator) ReconcilePeers(peers []*master_pb.ClusterNodeUpdate, startFrom time.Time) {
	ma.peerChansLock.Lock()
	defer ma.peerChansLock.Unlock()
	if ma.stopped {
		return
	}
	for _, peer := range peers {
		if peer == nil || !peer.IsAdd || peer.Address == "" {
			continue
		}
		address := pb.ServerAddress(peer.Address)
		if _, found := ma.findPeerKeyLocked(address); found {
			continue
		}
		stopChan := make(chan struct{})
		ma.peerChans[address] = stopChan
		ma.peerWg.Add(1)
		glog.V(0).Infof("reconcile attached missing peer %s", address)
		go func(addr pb.ServerAddress, ch chan struct{}) {
			defer ma.peerWg.Done()
			ma.loopSubscribeToOneFiler(ma.filer, ma.self, addr, startFrom, ch)
		}(address, stopChan)
	}
}

// Shutdown stops all peer metadata subscriptions and waits briefly for active
// loops to flush their final replay offsets before the filer store closes.
func (ma *MetaAggregator) Shutdown() {
	if ma == nil {
		return
	}
	ma.peerChansLock.Lock()
	ma.stopped = true
	for addr, ch := range ma.peerChans {
		close(ch)
		delete(ma.peerChans, addr)
	}
	ma.peerChansLock.Unlock()

	done := make(chan struct{})
	go func() {
		ma.peerWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	if ma.MetaLogBuffer != nil {
		ma.MetaLogBuffer.ShutdownLogBuffer()
	}
}

func (ma *MetaAggregator) HasRemotePeers() bool {
	ma.peerChansLock.Lock()
	defer ma.peerChansLock.Unlock()

	for address := range ma.peerChans {
		if address != ma.self {
			return true
		}
	}
	return false
}

// HasPeer reports whether address is currently a tracked filer peer (or this
// filer's own address). Callers use this to gate operations on known cluster
// members.
func (ma *MetaAggregator) HasPeer(address pb.ServerAddress) bool {
	if address == ma.self || address.Equals(ma.self) {
		return true
	}
	ma.peerChansLock.Lock()
	defer ma.peerChansLock.Unlock()
	for peer := range ma.peerChans {
		if peer == address || peer.Equals(address) {
			return true
		}
	}
	return false
}

const (
	// peerRetryBase is the wait after the first failed attempt to follow a peer.
	peerRetryBase = 2 * time.Second
	// peerRetryCap bounds the wait: a peer that stays unreachable costs one
	// attempt per peerRetryCap. A peer that comes back is followed at once,
	// because the master announces it and OnPeerUpdate starts a fresh loop.
	peerRetryCap = 30 * time.Second
)

// peerRetryDelay is the jittered wait after the given number of consecutive
// failed attempts (at least 1): peerRetryBase, doubling per failure up to peerRetryCap.
func peerRetryDelay(failures int) time.Duration {
	delay := peerRetryBase
	for i := 1; i < failures && delay < peerRetryCap; i++ {
		delay *= 2
	}
	if delay > peerRetryCap {
		delay = peerRetryCap
	}
	return util.JitteredDelay(delay)
}

// loopSubscribeToOneFiler follows one peer until stopChan closes. Each attempt
// resumes from the last offset it reached. After a failed attempt it waits
// peerRetryDelay, which grows with consecutive failures; an attempt that stayed
// connected for peerRetryCap ended a healthy stream, so the next failure starts
// the wait over. The wait ends at once when stopChan closes.
func (ma *MetaAggregator) loopSubscribeToOneFiler(f *Filer, self pb.ServerAddress, peer pb.ServerAddress, startFrom time.Time, stopChan chan struct{}) {
	lastTsNs := startFrom.UnixNano()
	failures := 0
	for {
		select {
		case <-stopChan:
			glog.V(0).Infof("stop subscribing peer %s meta change", peer)
			return
		default:
		}

		glog.V(0).Infof("loopSubscribeToOneFiler read %s start from %v %d", peer, time.Unix(0, lastTsNs), lastTsNs)
		attemptStart := time.Now()
		nextLastTsNs, err := ma.doSubscribeToOneFiler(f, self, peer, lastTsNs, stopChan)

		select {
		case <-stopChan:
			glog.V(0).Infof("stop subscribing peer %s meta change", peer)
			return
		default:
		}

		if err != nil {
			errLvl := glog.Level(0)
			if strings.Contains(err.Error(), "duplicated local subscription detected") {
				errLvl = glog.Level(4)
			}
			glog.V(errLvl).Infof("subscribing remote %s meta change: %v", peer, err)
		}
		if lastTsNs < nextLastTsNs {
			lastTsNs = nextLastTsNs
		}
		if time.Since(attemptStart) >= peerRetryCap {
			failures = 0
		}
		failures++

		timer := time.NewTimer(peerRetryDelay(failures))
		select {
		case <-stopChan:
			timer.Stop()
			glog.V(0).Infof("stop subscribing peer %s meta change", peer)
			return
		case <-timer.C:
		}
	}
}

func (ma *MetaAggregator) doSubscribeToOneFiler(f *Filer, self pb.ServerAddress, peer pb.ServerAddress, startFrom int64, stopChan <-chan struct{}) (int64, error) {

	/*
		Each filer reads the "filer.store.id", which is the store's signature when filer starts.

		When reading from other filers' local meta changes:
		* if the received change does not contain signature from self, apply the change to current filer store.

		Upon connecting to other filers, need to remember their signature and their offsets.

	*/

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if stopChan != nil {
		go func() {
			select {
			case <-stopChan:
				cancel()
			case <-ctx.Done():
			}
		}()
	}

	var maybeReplicateMetadataChange func(*filer_pb.SubscribeMetadataResponse)
	var flushOffset func(int64) error
	var persistedTsNs atomic.Int64
	var latestTsNs atomic.Int64
	lastPersistTime := time.Now()
	lastTsNs := startFrom

	peerSignature, err := ma.readFilerStoreSignature(ctx, peer)
	if err != nil {
		return lastTsNs, fmt.Errorf("connecting to peer filer %s: %v", peer, err)
	}

	// when filer store is not shared by multiple filers
	if peerSignature != f.Signature {
		if prevTsNs, err := ma.readOffset(f, peer, peerSignature); err == nil {
			lastTsNs = prevTsNs
		} else if errors.Is(err, ErrKvNotFound) {
			// No stored offset — this is the first time connecting to this peer.
			// Traverse the peer's full metadata tree so we get pre-existing data.
			// Record time before traversal and subtract a safety margin to
			// account for clock skew between this filer and the peer. Any
			// duplicate events replayed during the overlap are harmless since
			// Replay does upserts. We use wall-clock time (same domain as the
			// metadata stream TsNs) rather than entry Mtime which is a
			// different concept and can be set to arbitrary values.
			preTraverseTime := time.Now()
			glog.V(0).Infof("no previous offset for peer %s, starting full metadata sync", peer)
			if traverseErr := ma.traversePeerMetadata(ctx, f, peer); traverseErr != nil {
				return lastTsNs, fmt.Errorf("initial metadata sync from %s: %v", peer, traverseErr)
			}
			lastTsNs = preTraverseTime.Add(-time.Minute).UnixNano()
			if err := ma.updateOffset(f, peer, peerSignature, lastTsNs); err != nil {
				return lastTsNs, fmt.Errorf("save bootstrap offset for peer %s: %w", peer, err)
			}
			glog.V(0).Infof("completed full metadata sync from peer %s, will stream changes from %v", peer, time.Unix(0, lastTsNs))
		} else {
			return lastTsNs, fmt.Errorf("read offset for peer %s: %w", peer, err)
		}
		persistedTsNs.Store(lastTsNs)
		latestTsNs.Store(lastTsNs)

		// Periodically flush the latest applied peer offset even when a burst
		// ends before the inline 2s cadence or the stream goes idle, so an
		// unclean SIGKILL/OOMKill never rewinds hours of offset.
		var offsetFlushMu sync.Mutex
		flushOffset = func(ts int64) error {
			offsetFlushMu.Lock()
			defer offsetFlushMu.Unlock()
			if ts <= persistedTsNs.Load() {
				return nil
			}
			if err := ma.updateOffset(f, peer, peerSignature, ts); err != nil {
				return err
			}
			persistedTsNs.Store(ts)
			return nil
		}
		offsetTickerDone := make(chan struct{})
		go func() {
			defer close(offsetTickerDone)
			ticker := time.NewTicker(metaOffsetFlushInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if ts := latestTsNs.Load(); ts > persistedTsNs.Load() {
						if err := flushOffset(ts); err != nil {
							glog.V(1).Infof("periodic updateOffset %s: %v", peer, err)
						}
					}
				}
			}
		}()

		defer func() {
			cancel()
			<-offsetTickerDone
			if ts := latestTsNs.Load(); ts > persistedTsNs.Load() {
				if err := flushOffset(ts); err == nil {
					glog.V(0).Infof("last sync time with %s at %v (%d)", peer, time.Unix(0, ts), ts)
				} else {
					glog.Errorf("failed to save last sync time with %s at %v (%d)", peer, time.Unix(0, ts), ts)
				}
			}
		}()

		glog.V(0).Infof("follow peer: %v, last %v (%d)", peer, time.Unix(0, lastTsNs), lastTsNs)
		var counter int64
		var synced bool
		maybeReplicateMetadataChange = func(event *filer_pb.SubscribeMetadataResponse) {
			if err := ReplayWithTracker(f.Store, event, ma.replayTracker); err != nil {
				glog.Errorf("failed to reply metadata change from %v: %v", peer, err)
				return
			}
			if event.TsNs > latestTsNs.Load() {
				latestTsNs.Store(event.TsNs)
			}
			counter++
			if lastPersistTime.Add(2 * time.Second).Before(time.Now()) {
				if err := flushOffset(event.TsNs); err == nil {
					if event.TsNs < time.Now().Add(-2*time.Minute).UnixNano() {
						glog.V(0).Infof("sync with %s progressed to: %v %0.2f/sec", peer, time.Unix(0, event.TsNs), float64(counter)/2.0)
					} else if !synced {
						synced = true
						glog.V(0).Infof("synced with %s", peer)
					}
					lastPersistTime = time.Now()
					counter = 0
				} else {
					glog.V(0).Infof("failed to update offset for %v: %v", peer, err)
				}
			}
		}
	}

	processEventFn := func(event *filer_pb.SubscribeMetadataResponse) error {
		data, err := proto.Marshal(event)
		if err != nil {
			glog.Errorf("failed to marshal subscribed filer_pb.SubscribeMetadataResponse %+v: %v", event, err)
			return err
		}
		dir := event.Directory
		// println("received meta change", dir, "size", len(data))
		if err := ma.MetaLogBuffer.AddDataToBuffer([]byte(dir), data, event.TsNs); err != nil {
			glog.Errorf("failed to add data to log buffer for %s: %v", dir, err)
			return err
		}
		if maybeReplicateMetadataChange != nil {
			maybeReplicateMetadataChange(event)
		}
		return nil
	}

	glog.V(0).Infof("subscribing remote %s meta change: %v, clientId:%d", peer, time.Unix(0, lastTsNs), ma.filer.UniqueFilerId)
	err = pb.WithFilerClient(true, 0, peer, ma.grpcDialOption, func(client filer_pb.HanzoFilerClient) error {
		streamCtx, streamCancel := context.WithCancel(ctx)
		defer streamCancel()
		clientEpoch := atomic.AddInt32(&ma.filer.UniqueFilerEpoch, 1)
		// Construct a log file reader that reads chunks via the peer filer's LookupVolume.
		lookupFn := LookupFn(filerClient{client})
		logFileReaderFn := func(chunks []*filer_pb.FileChunk) (io.ReadCloser, error) {
			return NewChunkStreamReaderFromLookup(streamCtx, lookupFn, chunks), nil
		}

		stream, err := client.SubscribeLocalMetadata(streamCtx, &filer_pb.SubscribeMetadataRequest{
			ClientName:                   "filer:" + string(self),
			PathPrefix:                   "/",
			SinceNs:                      lastTsNs,
			ClientId:                     ma.filer.UniqueFilerId,
			ClientEpoch:                  clientEpoch,
			ClientSupportsBatching:       true,
			ClientSupportsMetadataChunks: true,
		})
		if err != nil {
			glog.V(0).Infof("SubscribeLocalMetadata %v: %v", peer, err)
			return fmt.Errorf("subscribe: %w", err)
		}

		processOne := func(event *filer_pb.SubscribeMetadataResponse) error {
			if err := processEventFn(event); err != nil {
				glog.V(0).Infof("SubscribeLocalMetadata process %v: %v", event, err)
				return fmt.Errorf("process %v: %w", event, err)
			}
			f.onMetadataChangeEvent(event)
			lastTsNs = event.TsNs
			return nil
		}

		var pendingRefs []*filer_pb.LogFileChunkRef

		for {
			resp, listenErr := stream.Recv()
			if listenErr == io.EOF {
				return nil
			}
			if listenErr != nil {
				glog.V(0).Infof("SubscribeLocalMetadata stream %v: %v", peer, listenErr)
				return listenErr
			}

			// Accumulate log file chunk references
			if len(resp.LogFileRefs) > 0 {
				pendingRefs = append(pendingRefs, resp.LogFileRefs...)
				continue
			}

			// Process accumulated refs (transition from disk to in-memory)
			if len(pendingRefs) > 0 {
				lastTs, readErr := pb.ReadLogFileRefs(pendingRefs, logFileReaderFn,
					lastTsNs, 0, pb.PathFilter{PathPrefix: "/"},
					func(event *filer_pb.SubscribeMetadataResponse) error {
						return processOne(event)
					})
				if readErr != nil {
					return fmt.Errorf("read log file refs from %s: %w", peer, readErr)
				}
				if lastTs > 0 {
					lastTsNs = lastTs
					if lastTs > latestTsNs.Load() {
						latestTsNs.Store(lastTs)
					}
					if flushOffset != nil {
						_ = flushOffset(lastTs)
					}
				}
				pendingRefs = nil
			}

			if resp.EventNotification != nil {
				if err := processOne(resp); err != nil {
					return err
				}
			}
			// Process any additional batched events. Mirror the envelope's nil
			// guard: the server can fold a freshness signal (nil EventNotification)
			// into the batched tail, and processOne dereferences it.
			for _, batchedEvent := range resp.Events {
				if batchedEvent.EventNotification == nil {
					continue
				}
				if err := processOne(batchedEvent); err != nil {
					return err
				}
			}
		}
	})
	return lastTsNs, err
}

// traversePeerMetadata does a full BFS traversal of a peer filer's metadata
// and inserts all entries into the local store. This is used when a filer
// connects to a peer for the first time and needs to bootstrap pre-existing data.
func (ma *MetaAggregator) traversePeerMetadata(parentCtx context.Context, f *Filer, peer pb.ServerAddress) error {
	return pb.WithFilerClient(true, 0, peer, ma.grpcDialOption, func(client filer_pb.HanzoFilerClient) error {
		ctx, cancel := context.WithCancel(parentCtx)
		defer cancel()
		stream, err := client.TraverseBfsMetadata(ctx, &filer_pb.TraverseBfsMetadataRequest{
			Directory:        "/",
			ExcludedPrefixes: []string{SystemLogDir},
		})
		if err != nil {
			return fmt.Errorf("traverse bfs metadata: %w", err)
		}
		var count int64
		for {
			resp, recvErr := stream.Recv()
			if recvErr == io.EOF {
				break
			}
			if recvErr != nil {
				return fmt.Errorf("traverse bfs metadata recv: %w", recvErr)
			}
			if resp.Entry == nil {
				continue
			}
			fullpath := util.Join(resp.Directory, resp.Entry.Name)
			entry := FromPbEntry(resp.Directory, resp.Entry)
			if insertErr := f.Store.InsertEntry(ctx, entry); insertErr != nil {
				// Entry may already exist (root dir, or partial previous bootstrap).
				existing, findErr := f.Store.FindEntry(ctx, entry.FullPath)
				if findErr != nil {
					return fmt.Errorf("insert entry %s: %w", fullpath, insertErr)
				}
				// Only overwrite if the peer's entry is newer.
				if entry.Attr.Mtime.After(existing.Attr.Mtime) {
					if updateErr := f.Store.UpdateEntry(ctx, entry); updateErr != nil {
						return fmt.Errorf("update entry %s: %w", fullpath, updateErr)
					}
				} else {
					glog.V(1).Infof("skip older peer entry %s (peer mtime %v <= local mtime %v)", fullpath, entry.Attr.Mtime, existing.Attr.Mtime)
				}
			}
			if f.entryCache != nil {
				f.entryCache.Delete(entry.FullPath)
			}
			if entry.IsDirectory() && f.IsBucket(entry) {
				BumpBucketMutationGen()
			}
			count++
			if count%10000 == 0 {
				glog.V(0).Infof("synced %d entries from peer %s", count, peer)
			}
		}
		glog.V(0).Infof("synced %d entries total from peer %s", count, peer)
		return nil
	})
}

func (ma *MetaAggregator) readFilerStoreSignature(ctx context.Context, peer pb.ServerAddress) (sig int32, err error) {
	err = pb.WithFilerClient(false, 0, peer, ma.grpcDialOption, func(client filer_pb.HanzoFilerClient) error {
		resp, err := client.GetFilerConfiguration(ctx, &filer_pb.GetFilerConfigurationRequest{})
		if err != nil {
			return err
		}
		sig = resp.Signature
		return nil
	})
	return
}

const (
	MetaOffsetPrefix = "Meta"
)

// metaOffsetFlushInterval controls how often doSubscribeToOneFiler flushes an
// advanced peer readOffset when no inline 2s flush has persisted it yet.
var metaOffsetFlushInterval = 5 * time.Second

func GetPeerMetaOffsetKey(peerSignature int32) []byte {
	key := []byte(MetaOffsetPrefix + "xxxx")
	util.Uint32toBytes(key[len(MetaOffsetPrefix):], uint32(peerSignature))
	return key
}

func (ma *MetaAggregator) readOffset(f *Filer, peer pb.ServerAddress, peerSignature int32) (lastTsNs int64, err error) {

	key := GetPeerMetaOffsetKey(peerSignature)

	value, err := f.Store.KvGet(context.Background(), key)

	if err != nil {
		return 0, fmt.Errorf("readOffset %s : %w", peer, err)
	}

	lastTsNs = int64(util.BytesToUint64(value))

	glog.V(0).Infof("readOffset %s : %d", peer, lastTsNs)

	return
}

func (ma *MetaAggregator) updateOffset(f *Filer, peer pb.ServerAddress, peerSignature int32, lastTsNs int64) (err error) {

	key := GetPeerMetaOffsetKey(peerSignature)

	value := make([]byte, 8)
	util.Uint64toBytes(value, uint64(lastTsNs))

	err = f.Store.KvPut(context.Background(), key, value)

	if err != nil {
		return fmt.Errorf("updateOffset %s : %v", peer, err)
	}

	glog.V(4).Infof("updateOffset %s : %d", peer, lastTsNs)

	return
}

// filerClient adapts a HanzoFilerClient to the FilerClient interface
// for use with LookupFn. Used by MetaAggregator to resolve volume IDs
// on peer filers.
type filerClient struct {
	client filer_pb.HanzoFilerClient
}

func (fc filerClient) WithFilerClient(streamingMode bool, fn func(filer_pb.HanzoFilerClient) error) error {
	return fn(fc.client)
}

func (fc filerClient) AdjustedUrl(location *filer_pb.Location) string {
	return location.Url
}

func (fc filerClient) GetDataCenter() string {
	return ""
}

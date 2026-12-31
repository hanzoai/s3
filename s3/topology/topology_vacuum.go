package topology

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/s3/s3/util"

	"hanzo.ai/s3/s3/pb"

	"hanzo.ai/s3/s3/storage"
	"hanzo.ai/s3/s3/storage/needle"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
)

// ErrVacuumInProgress is returned by Topology.Vacuum when another vacuum pass
// already holds the topology vacuum lock.
var ErrVacuumInProgress = errors.New("vacuum is already running")

const (
	defaultVacuumCheckTimeout       = 2 * time.Minute
	defaultVacuumCompactIdleTimeout = 5 * time.Minute
	defaultVacuumCompactMaxTimeout  = 15 * time.Minute
	defaultVacuumCommitTimeout      = 2 * time.Minute
	defaultVacuumCleanupTimeout     = 2 * time.Minute
)

// Package-level timeout knobs (swappable in tests).
var (
	vacuumCheckTimeout       = defaultVacuumCheckTimeout
	vacuumCompactIdleTimeout = defaultVacuumCompactIdleTimeout
	vacuumCompactMaxTimeout  = defaultVacuumCompactMaxTimeout
	vacuumCommitTimeout      = defaultVacuumCommitTimeout
	vacuumCleanupTimeout     = defaultVacuumCleanupTimeout
)

func (t *Topology) batchVacuumVolumeCheck(grpcDialOption pb.DialOption, vid needle.VolumeId,
	locationlist *VolumeLocationList, garbageThreshold float64) (*VolumeLocationList, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), vacuumCheckTimeout)
	defer cancel()

	ch := make(chan int, locationlist.Length())
	errCount := int32(0)
	for index, dn := range locationlist.list {
		go func(index int, url pb.ServerAddress, vid needle.VolumeId) {
			result := -1
			err := operation.WithVolumeServerClient(false, url, grpcDialOption, func(volumeServerClient volume_server_pb.VolumeServerClient) error {
				resp, err := volumeServerClient.VacuumVolumeCheck(ctx, &volume_server_pb.VacuumVolumeCheckRequest{
					VolumeId: uint32(vid),
				})
				if err != nil {
					return err
				}
				if resp.GarbageRatio >= garbageThreshold {
					result = index
				}
				return nil
			})
			if err != nil {
				atomic.AddInt32(&errCount, 1)
				glog.V(0).Infof("Checking vacuuming %d on %s: %v", vid, url, err)
			}
			ch <- result
		}(index, dn.ServerAddress(), vid)
	}
	vacuumLocationList := NewVolumeLocationList()

	for range locationlist.list {
		select {
		case index := <-ch:
			if index != -1 {
				vacuumLocationList.list = append(vacuumLocationList.list, locationlist.list[index])
			}
		case <-ctx.Done():
			glog.Warningf("Checking vacuuming %d timed out after %v", vid, vacuumCheckTimeout)
			return vacuumLocationList, false
		}
	}
	return vacuumLocationList, errCount == 0 && len(vacuumLocationList.list) > 0
}

func (t *Topology) batchVacuumVolumeCompact(grpcDialOption pb.DialOption, vl *VolumeLayout, vid needle.VolumeId,
	locationlist *VolumeLocationList, preallocate int64) bool {
	// One replica that fails ends the others: a partly compacted volume is
	// never committed. Bounded by both a per-progress idle timeout (5m) and a
	// hard per-volume cap (15m) so a stalled ZAP stream can never wedge
	// vacuumLockCounter for 93 minutes.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	idleTimeout := vacuumCompactIdleTimeout
	maxTimeout := vacuumCompactMaxTimeout

	ch := make(chan bool, locationlist.Length())
	for index, dn := range locationlist.list {
		go func(index int, url pb.ServerAddress, vid needle.VolumeId) {
			glog.V(0).Infoln(index, "Start vacuuming", vid, "on", url)
			err := operation.WithVolumeServerClient(true, url, grpcDialOption, func(volumeServerClient volume_server_pb.VolumeServerClient) error {
				return operation.CompactVolumeBounded(ctx, volumeServerClient, &volume_server_pb.VacuumVolumeCompactRequest{
					VolumeId:    uint32(vid),
					Preallocate: preallocate,
				}, idleTimeout, maxTimeout, func(resp *volume_server_pb.VacuumVolumeCompactResponse) {
					glog.V(0).Infof("%d vacuum %d on %s processed %d bytes, loadAvg %.02f%%",
						index, vid, url, resp.ProcessedBytes, resp.LoadAvg_1M*100)
				})
			})
			if err != nil {
				glog.Errorf("Error when vacuuming %d on %s: %v", vid, url, err)
				ch <- false
			} else {
				glog.V(0).Infof("Complete vacuuming %d on %s", vid, url)
				ch <- true
			}
		}(index, dn.ServerAddress(), vid)
	}
	isVacuumSuccess := true
	for range locationlist.list {
		if !<-ch {
			isVacuumSuccess = false
			cancel()
		}
	}
	return isVacuumSuccess
}

func (t *Topology) batchVacuumVolumeCommit(grpcDialOption pb.DialOption, vl *VolumeLayout, vid needle.VolumeId, vacuumLocationList, locationList *VolumeLocationList) bool {
	isCommitSuccess := true
	isReadOnly := false
	isFullCapacity := false
	for _, dn := range vacuumLocationList.list {
		glog.V(0).Infoln("Start Committing vacuum", vid, "on", dn.Url())
		err := operation.WithVolumeServerClient(false, dn.ServerAddress(), grpcDialOption, func(volumeServerClient volume_server_pb.VolumeServerClient) error {
			ctx, cancel := context.WithTimeout(context.Background(), vacuumCommitTimeout)
			defer cancel()
			resp, err := volumeServerClient.VacuumVolumeCommit(ctx, &volume_server_pb.VacuumVolumeCommitRequest{
				VolumeId: uint32(vid),
			})
			if resp != nil {
				if resp.IsReadOnly {
					isReadOnly = true
				}
				if resp.VolumeSize > t.volumeSizeLimit {
					isFullCapacity = true
				}
			}
			return err
		})
		if err != nil {
			glog.Errorf("Error when committing vacuum %d on %s: %v", vid, dn.Url(), err)
			isCommitSuccess = false
		} else {
			glog.V(0).Infof("Complete Committing vacuum %d on %s", vid, dn.Url())
		}
	}

	//we should check the status of all replicas
	if len(locationList.list) > len(vacuumLocationList.list) {
		for _, dn := range locationList.list {
			isFound := false
			for _, dnVaccum := range vacuumLocationList.list {
				if dn.id == dnVaccum.id {
					isFound = true
					break
				}
			}
			if !isFound {
				err := operation.WithVolumeServerClient(false, dn.ServerAddress(), grpcDialOption, func(volumeServerClient volume_server_pb.VolumeServerClient) error {
					ctx, cancel := context.WithTimeout(context.Background(), vacuumCommitTimeout)
					defer cancel()
					resp, err := volumeServerClient.VolumeStatus(ctx, &volume_server_pb.VolumeStatusRequest{
						VolumeId: uint32(vid),
					})
					if resp != nil {
						if resp.IsReadOnly {
							isReadOnly = true
						}
						if resp.VolumeSize > t.volumeSizeLimit {
							isFullCapacity = true
						}
					}
					return err
				})
				if err != nil {
					glog.Errorf("Error when checking volume %d status on %s: %v", vid, dn.Url(), err)
					//we mark volume read-only, since the volume state is unknown
					isReadOnly = true
				}
			}
		}
	}

	if isCommitSuccess {

		//record vacuum time of volume
		vl.accessLock.Lock()
		vl.vacuumedVolumes[vid] = time.Now()
		vl.accessLock.Unlock()

		for _, dn := range vacuumLocationList.list {
			vl.SetVolumeAvailable(dn, vid, isReadOnly, isFullCapacity)
		}
	}
	return isCommitSuccess
}

func (t *Topology) batchVacuumVolumeCleanup(grpcDialOption pb.DialOption, vl *VolumeLayout, vid needle.VolumeId, locationlist *VolumeLocationList) {
	for _, dn := range locationlist.list {
		glog.V(0).Infoln("Start cleaning up", vid, "on", dn.Url())
		err := operation.WithVolumeServerClient(false, dn.ServerAddress(), grpcDialOption, func(volumeServerClient volume_server_pb.VolumeServerClient) error {
			ctx, cancel := context.WithTimeout(context.Background(), vacuumCleanupTimeout)
			defer cancel()
			_, err := volumeServerClient.VacuumVolumeCleanup(ctx, &volume_server_pb.VacuumVolumeCleanupRequest{
				VolumeId: uint32(vid),
			})
			return err
		})
		if err != nil {
			glog.Errorf("Error when cleaning up vacuum %d on %s: %v", vid, dn.Url(), err)
		} else {
			glog.V(0).Infof("Complete cleaning up vacuum %d on %s", vid, dn.Url())
		}
	}
}

func (t *Topology) Vacuum(grpcDialOption pb.DialOption, garbageThreshold float64, maxParallelVacuumPerServer int, volumeId uint32, collection string, preallocate int64, automatic bool) error {

	// if there is vacuum going on, return ErrVacuumInProgress immediately
	swapped := atomic.CompareAndSwapInt64(&t.vacuumLockCounter, 0, 1)
	if !swapped {
		glog.V(0).Infof("Vacuum is already running")
		return ErrVacuumInProgress
	}
	defer atomic.StoreInt64(&t.vacuumLockCounter, 0)

	// now only one vacuum process going on

	glog.V(1).Infof("Start vacuum on demand with threshold: %f collection: %s volumeId: %d",
		garbageThreshold, collection, volumeId)
	for _, col := range t.collectionMap.Items() {
		c := col.(*Collection)
		if collection != "" && collection != c.Name {
			continue
		}
		for _, vl := range c.storageType2VolumeLayout.Items() {
			if vl != nil {
				volumeLayout := vl.(*VolumeLayout)
				if volumeId > 0 {
					vid := needle.VolumeId(volumeId)
					volumeLayout.accessLock.RLock()
					locationList, ok := volumeLayout.vid2location[vid]
					if ok {
						locationList = locationList.Copy()
					}
					volumeLayout.accessLock.RUnlock()
					if ok {
						t.vacuumOneVolumeId(grpcDialOption, volumeLayout, c, garbageThreshold, locationList, vid, preallocate, false)
					}
				} else {
					t.vacuumOneVolumeLayout(grpcDialOption, volumeLayout, c, garbageThreshold, maxParallelVacuumPerServer, preallocate, automatic)
				}
			}
			if automatic && t.IsVacuumDisabled() {
				break
			}
		}
		if automatic && t.IsVacuumDisabled() {
			glog.V(0).Infof("Vacuum is disabled")
			break
		}
	}
	return nil
}

const (
	underReplicatedInitialBackoff = 1 * time.Minute
	underReplicatedMaxBackoff     = 30 * time.Minute
	vacuumQuotaFallbackInterval   = 10 * time.Second
)

type underReplicatedSkipState struct {
	replicaCount int
	backoff      time.Duration
	nextRetryAt  time.Time
}

// shouldSkipUnderReplicated records an under-replicated skip for vid and
// returns true when the skip should be logged (first observation, replica count
// changed, or exponential backoff window expired). Unchanged under-replicated
// volumes back off from 1m up to 30m instead of hammering logs and quota.
func (t *Topology) shouldSkipUnderReplicated(vid needle.VolumeId, replicaCount int, now time.Time) bool {
	t.underReplicatedSkipLock.Lock()
	defer t.underReplicatedSkipLock.Unlock()

	if t.underReplicatedSkip == nil {
		t.underReplicatedSkip = make(map[needle.VolumeId]underReplicatedSkipState)
	}
	state, ok := t.underReplicatedSkip[vid]
	if !ok || state.replicaCount != replicaCount {
		t.underReplicatedSkip[vid] = underReplicatedSkipState{
			replicaCount: replicaCount,
			backoff:      underReplicatedInitialBackoff,
			nextRetryAt:  now.Add(underReplicatedInitialBackoff),
		}
		return true
	}
	if now.Before(state.nextRetryAt) {
		return false
	}
	nextBackoff := state.backoff * 2
	if nextBackoff <= 0 || nextBackoff > underReplicatedMaxBackoff {
		nextBackoff = underReplicatedMaxBackoff
	}
	state.backoff = nextBackoff
	state.nextRetryAt = now.Add(nextBackoff)
	t.underReplicatedSkip[vid] = state
	return true
}

func (t *Topology) clearUnderReplicatedSkip(vid needle.VolumeId) {
	t.underReplicatedSkipLock.Lock()
	defer t.underReplicatedSkipLock.Unlock()
	if t.underReplicatedSkip != nil {
		delete(t.underReplicatedSkip, vid)
	}
}

// volumeNeedsVacuumCheck uses the heartbeat-reported VolumeInfo already held
// in memory on the master to skip automatic VacuumVolumeCheck RPCs when every
// replica is known to be strictly below garbageThreshold.
func (t *Topology) volumeNeedsVacuumCheck(vid needle.VolumeId, locationList *VolumeLocationList, garbageThreshold float64) bool {
	if locationList == nil || locationList.Length() == 0 {
		return false
	}
	if garbageThreshold <= 0 {
		return true
	}
	for _, dn := range locationList.list {
		vInfo, err := dn.GetVolumesById(vid)
		if err != nil {
			// Unknown replica state: fall back to live RPC check.
			return true
		}
		if vInfo.DeleteCount == 0 {
			continue
		}
		// Match Volume.garbageLevel() fallback for .sdx-converted indexes
		// where DeleteCount > 0 but DeletedByteCount == 0.
		if vInfo.DeletedByteCount == 0 {
			return true
		}
		if vInfo.Size == 0 {
			continue
		}
		if float64(vInfo.DeletedByteCount)/float64(vInfo.Size) >= garbageThreshold {
			return true
		}
	}
	return false
}

func (t *Topology) vacuumOneVolumeLayout(grpcDialOption pb.DialOption, volumeLayout *VolumeLayout, c *Collection, garbageThreshold float64, maxParallelVacuumPerServer int, preallocate int64, automatic bool) {
	if maxParallelVacuumPerServer <= 0 {
		maxParallelVacuumPerServer = 1
	}

	now := time.Now()
	skippedUnderReplicated := 0
	loggedUnderReplicated := 0

	volumeLayout.accessLock.RLock()
	todoVolumeMap := make(map[needle.VolumeId]*VolumeLocationList)
	for vid, locationList := range volumeLayout.vid2location {
		if locationList == nil || locationList.Length() == 0 {
			continue
		}
		// Pre-filter read-only and under-replicated volumes BEFORE debiting
		// per-server quota so ineligible volumes never trigger quota stalls
		// or 10-second sleep loops.
		if volumeLayout.readonlyVolumes.IsTrue(vid) {
			continue
		}
		if !volumeLayout.enoughCopies(vid) {
			skippedUnderReplicated++
			if t.shouldSkipUnderReplicated(vid, locationList.Length(), now) {
				loggedUnderReplicated++
			}
			continue
		}
		t.clearUnderReplicatedSkip(vid)
		if automatic && !t.volumeNeedsVacuumCheck(vid, locationList, garbageThreshold) {
			continue
		}
		todoVolumeMap[vid] = locationList.Copy()
	}
	volumeLayout.accessLock.RUnlock()

	if loggedUnderReplicated > 0 {
		glog.Warningf("skip vacuuming collection %q: %d under-replicated volume(s) (backing off unchanged volumes)", c.Name, skippedUnderReplicated)
	}
	if len(todoVolumeMap) == 0 {
		return
	}

	// limiter for each volume server
	limiter := make(map[NodeId]int)
	var limiterLock sync.Mutex
	for _, locationList := range todoVolumeMap {
		for _, dn := range locationList.list {
			if _, ok := limiter[dn.Id()]; !ok {
				limiter[dn.Id()] = maxParallelVacuumPerServer
			}
		}
	}

	executor := util.NewLimitedConcurrentExecutor(100)
	quotaFreed := make(chan struct{}, 1)

	var wg sync.WaitGroup

	for len(todoVolumeMap) > 0 {
		pendingVolumeMap := make(map[needle.VolumeId]*VolumeLocationList)
		for vid, locationList := range todoVolumeMap {
			if automatic && (t.IsVacuumDisabled() || !t.IsWriter()) {
				break
			}

			// Atomically check and debit quota across all replicas under a
			// single lock acquisition.
			limiterLock.Lock()
			hasEnoughQuota := true
			for _, dn := range locationList.list {
				if limiter[dn.Id()] <= 0 {
					hasEnoughQuota = false
					break
				}
			}
			if hasEnoughQuota {
				for _, dn := range locationList.list {
					limiter[dn.Id()]--
				}
			}
			limiterLock.Unlock()

			if !hasEnoughQuota {
				pendingVolumeMap[vid] = locationList
				continue
			}

			wg.Add(1)
			vidCopy := vid
			locCopy := locationList
			executor.Execute(func() {
				defer func() {
					limiterLock.Lock()
					for _, dn := range locCopy.list {
						limiter[dn.Id()]++
					}
					limiterLock.Unlock()
					select {
					case quotaFreed <- struct{}{}:
					default:
					}
					wg.Done()
				}()
				t.vacuumOneVolumeId(grpcDialOption, volumeLayout, c, garbageThreshold, locCopy, vidCopy, preallocate, true)
			})
		}
		if automatic && (t.IsVacuumDisabled() || !t.IsWriter()) {
			break
		}
		if len(todoVolumeMap) == len(pendingVolumeMap) {
			fallback := time.NewTimer(vacuumQuotaFallbackInterval)
			select {
			case <-quotaFreed:
				if !fallback.Stop() {
					select {
					case <-fallback.C:
					default:
					}
				}
			case <-fallback.C:
			}
		}
		todoVolumeMap = pendingVolumeMap
	}

	wg.Wait()

}

// skipReadOnly is set by the background scan and all-volumes sweep, where a
// read-only flag usually means an unhealthy disk. An explicit volumeId clears
// it so a benignly read-only (full/oversized) volume can be reclaimed.
func (t *Topology) vacuumOneVolumeId(grpcDialOption pb.DialOption, volumeLayout *VolumeLayout, c *Collection, garbageThreshold float64, locationList *VolumeLocationList, vid needle.VolumeId, preallocate int64, skipReadOnly bool) {
	volumeLayout.accessLock.RLock()
	isReadOnly := volumeLayout.readonlyVolumes.IsTrue(vid)
	isEnoughCopies := volumeLayout.enoughCopies(vid)
	volumeLayout.accessLock.RUnlock()

	if isReadOnly {
		if skipReadOnly {
			return
		}
		glog.V(0).Infof("vacuuming read-only volume %d on explicit request", vid)
	}
	if !isEnoughCopies {
		if t.shouldSkipUnderReplicated(vid, locationList.Length(), time.Now()) {
			glog.Warningf("skip vacuuming: not enough copies for volume:%d", vid)
		} else {
			glog.V(2).Infof("skip vacuuming (backed off): not enough copies for volume:%d", vid)
		}
		return
	}
	t.clearUnderReplicatedSkip(vid)

	glog.V(1).Infof("check vacuum on collection:%s volume:%d", c.Name, vid)
	if vacuumLocationList, needVacuum := t.batchVacuumVolumeCheck(
		grpcDialOption, vid, locationList, garbageThreshold); needVacuum {
		// no new writes while the volume is compacted
		wasWritable := volumeLayout.DrainAndRemoveFromWritable(vid)
		done := false
		if t.batchVacuumVolumeCompact(grpcDialOption, volumeLayout, vid, vacuumLocationList, preallocate) {
			done = t.batchVacuumVolumeCommit(grpcDialOption, volumeLayout, vid, vacuumLocationList, locationList)
		} else {
			t.batchVacuumVolumeCleanup(grpcDialOption, volumeLayout, vid, vacuumLocationList)
		}
		if !done && wasWritable {
			// nothing else would give it back: heartbeats only report changes
			volumeLayout.EnsureCorrectWritables(&storage.VolumeInfo{Id: vid})
		}
	}
}

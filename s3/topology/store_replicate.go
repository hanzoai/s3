package topology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/security"
	"hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/storage"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/types"
	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/util/buffer_pool"
	util_http "hanzo.ai/s3/s3/util/http"
)

// ReplicatedWrite writes a needle to the local volume and fans it out to all
// remote replica locations. When type=replicate is set, the request is itself
// a forwarded replication and no further remote lookups are performed.
// Returns isUnchanged=true when the local write determined the needle content
// was already present.
func ReplicatedWrite(ctx context.Context, masterFn operation.GetMasterFn, grpcDialOption pb.DialOption, s *storage.Store, volumeId needle.VolumeId, n *needle.Needle, r *http.Request, contentMd5 string) (isUnchanged bool, err error) {
	return replicatedWriteWithBreaker(ctx, masterFn, grpcDialOption, s, volumeId, n, r, contentMd5, defaultReplicaBreaker)
}

func replicatedWriteWithBreaker(ctx context.Context, masterFn operation.GetMasterFn, grpcDialOption pb.DialOption, s *storage.Store, volumeId needle.VolumeId, n *needle.Needle, r *http.Request, contentMd5 string, breaker *ReplicaBreaker) (isUnchanged bool, err error) {
	var remoteLocations []operation.Location
	if r.FormValue("type") != "replicate" {
		// this is the initial request
		remoteLocations, err = getWritableRemoteReplicationsCtx(ctx, s, grpcDialOption, volumeId, masterFn)
		if err != nil {
			glog.V(0).Infoln(err)
			return
		}
	}
	return replicatedWriteWithLocations(ctx, s, remoteLocations, volumeId, n, r, contentMd5, breaker)
}

func deduplicateRemoteLocations(remoteLocations []operation.Location, selfUrl string) []operation.Location {
	if len(remoteLocations) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(remoteLocations))
	unique := make([]operation.Location, 0, len(remoteLocations))
	for _, loc := range remoteLocations {
		if loc.Url == "" || (selfUrl != "" && loc.Url == selfUrl) {
			continue
		}
		if _, dup := seen[loc.Url]; dup {
			continue
		}
		seen[loc.Url] = struct{}{}
		unique = append(unique, loc)
	}
	return unique
}

func deleteRemoteOrphanNeedle(targetUrl string, jwt security.EncodedJwt) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cleanupCtx, http.MethodDelete, targetUrl, nil)
	if err != nil {
		return err
	}
	if jwt != "" {
		req.Header.Set("Authorization", "BEARER "+string(jwt))
	}
	var resp *http.Response
	if client := util_http.GetGlobalHttpClient(); client != nil {
		resp, err = client.Do(req)
	} else {
		resp, err = http.DefaultClient.Do(req)
	}
	if err != nil {
		return err
	}
	defer util_http.CloseResponse(resp)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("orphan delete %s returned status %d", targetUrl, resp.StatusCode)
}

func replicatedWriteWithLocations(ctx context.Context, s *storage.Store, remoteLocations []operation.Location, volumeId needle.VolumeId, n *needle.Needle, r *http.Request, contentMd5 string, breaker *ReplicaBreaker) (isUnchanged bool, err error) {
	//check JWT
	jwt := security.GetJwt(r)

	isPrimaryWrite := r.FormValue("type") != "replicate"
	localVol := s.GetVolume(volumeId)
	selfUrl := ""
	if localVol != nil && s.Ip != "" && s.Port != 0 {
		selfUrl = util.JoinHostPort(s.Ip, s.Port)
	}
	remoteLocations = deduplicateRemoteLocations(remoteLocations, selfUrl)

	var peerUrls []string
	if isPrimaryWrite {
		// Durability-threshold invariant: NEVER acknowledge a write below the
		// volume's required replication factor. Fail closed BEFORE touching local disk.
		if localVol != nil {
			copyCount := localVol.ReplicaPlacement.GetCopyCount()
			requiredRemote := max(0, copyCount-1)
			if len(remoteLocations) < requiredRemote {
				return false, fmt.Errorf("durability threshold not met for volume %d: have %d remote replicas + 1 local, require %d copies",
					volumeId, len(remoteLocations), copyCount)
			}
		} else if len(remoteLocations) == 0 {
			return false, fmt.Errorf("durability threshold not met for volume %d: volume not local and 0 remote replicas available",
				volumeId)
		}

		// Fail fast BEFORE writing locally if ANY required replica is already
		// known read-only or unavailable. AllowAll is atomic so a blocked peer
		// never wedges another peer in half-open state.
		if len(remoteLocations) > 0 {
			peerUrls = make([]string, len(remoteLocations))
			for i, location := range remoteLocations {
				peerUrls[i] = location.Url
			}
			if bErr := breaker.AllowAll(volumeId, peerUrls); bErr != nil {
				return false, bErr
			}
		}
	}

	// read fsync value
	fsync := false
	if r.FormValue("fsync") == "true" {
		fsync = true
	}

	replicaCount := len(remoteLocations)

	if replicaCount > 0 {
		// Record replication duration histogram for the overall write operation
		defer func(t time.Time) {
			stats.VolumeServerReplicationHistogram.WithLabelValues(stats.ReplicationOpWrite).Observe(time.Since(t).Seconds())
		}(time.Now())
	}

	localWritten := false
	existedBefore := false
	if localVol != nil {
		existedBefore = localVol.HasNeedle(n.Id)
		start := time.Now()

		inFlightGauge := stats.VolumeServerInFlightRequestsGauge.WithLabelValues(stats.WriteToLocalDisk)
		inFlightGauge.Inc()
		defer inFlightGauge.Dec()

		isUnchanged, err = s.WriteVolumeNeedle(volumeId, n, true, fsync)
		stats.VolumeServerRequestHistogram.WithLabelValues(stats.WriteToLocalDisk).Observe(time.Since(start).Seconds())
		if err != nil {
			if len(peerUrls) > 0 {
				breaker.ReleaseProbes(volumeId, peerUrls)
			}
			stats.VolumeServerHandlerCounter.WithLabelValues(stats.ErrorWriteToLocalDisk).Inc()
			err = fmt.Errorf("failed to write to local disk: %w", err)
			glog.V(0).Infoln(err)
			return
		}
		localWritten = true
	}

	// Observe replication targets histogram for all operations (including zero)
	stats.VolumeServerReplicationTargets.Observe(float64(replicaCount))

	if replicaCount > 0 { //send to other replica locations
		start := time.Now()

		inFlightGauge := stats.VolumeServerInFlightRequestsGauge.WithLabelValues(stats.WriteToReplicas)
		inFlightGauge.Inc()
		defer inFlightGauge.Dec()

		var succeededMu sync.Mutex
		var succeededPeers []string

		err = DistributedOperation(ctx, remoteLocations, func(opCtx context.Context, location operation.Location) error {
			u := url.URL{
				Scheme: "http",
				Host:   location.Url,
				Path:   r.URL.Path,
			}
			q := url.Values{
				"type": {"replicate"},
				"ttl":  {n.Ttl.String()},
			}
			if n.LastModified > 0 {
				q.Set("ts", strconv.FormatUint(n.LastModified, 10))
			}
			if n.IsChunkedManifest() {
				q.Set("cm", "true")
			}
			u.RawQuery = q.Encode()

			pairMap := make(map[string]string)
			if n.HasPairs() {
				tmpMap := make(map[string]string)
				err := json.Unmarshal(n.Pairs, &tmpMap)
				if err != nil {
					stats.VolumeServerHandlerCounter.WithLabelValues(stats.ErrorUnmarshalPairs).Inc()
					glog.V(0).Infoln("Unmarshal pairs error:", err)
				}
				for k, v := range tmpMap {
					pairMap[needle.PairNamePrefix+k] = v
				}
			}
			bytesBuffer := buffer_pool.SyncPoolGetBuffer()
			defer buffer_pool.SyncPoolPutBuffer(bytesBuffer)

			// volume server do not know about encryption
			// TODO optimize here to compress data only once
			uploadOption := &operation.UploadOption{
				UploadUrl:         u.String(),
				Filename:          string(n.Name),
				Cipher:            false,
				IsInputCompressed: n.IsCompressed(),
				IsReplication:     true,
				MimeType:          string(n.Mime),
				PairMap:           pairMap,
				Jwt:               jwt,
				Md5:               contentMd5,
				BytesBuffer:       bytesBuffer,
				MaxAttempts:       1, // fail fast on a dead replica; the client write retries
			}

			uploader, err := operation.NewUploader()
			if err != nil {
				breaker.LogFailure(volumeId, location.Url, err)
				return err
			}
			// a silent peer must not hold the write open
			sendCtx, cancel := context.WithTimeout(opCtx, operation.ReplicaTimeout(len(n.Data)))
			defer cancel()
			_, err = uploader.UploadData(sendCtx, n.Data, uploadOption)
			if err != nil {
				if errors.Is(err, context.Canceled) && ctx.Err() == nil {
					// Sibling replica failed first and cancelled opCtx; release any
					// half-open probe without falsely poisoning this peer's breaker.
					breaker.ReleaseProbe(volumeId, location.Url)
				} else {
					breaker.LogFailure(volumeId, location.Url, err)
				}
			} else {
				breaker.RecordSuccess(volumeId, location.Url)
				succeededMu.Lock()
				succeededPeers = append(succeededPeers, location.Url)
				succeededMu.Unlock()
			}
			return err
		})
		stats.VolumeServerRequestHistogram.WithLabelValues(stats.WriteToReplicas).Observe(time.Since(start).Seconds())
		if err != nil {
			// Durability threshold was NOT met: clean up local orphan needle and
			// best-effort clean up any remote peer that accepted the partial write.
			if localWritten && !isUnchanged && !existedBefore {
				tombstone := &needle.Needle{Id: n.Id, Cookie: n.Cookie}
				if _, delErr := s.DeleteVolumeNeedle(volumeId, tombstone); delErr != nil {
					glog.Warningf("failed to clean up local orphan needle %d,%s after replica failure: %v",
						volumeId, n.Id.String(), delErr)
				}
			}
			if !isUnchanged && !existedBefore {
				succeededMu.Lock()
				peersToClean := append([]string(nil), succeededPeers...)
				succeededMu.Unlock()
				for _, peer := range peersToClean {
					delURL := "http://" + peer + r.URL.Path + "?type=replicate"
					if delErr := deleteRemoteOrphanNeedle(delURL, jwt); delErr != nil {
						glog.Warningf("failed to clean up remote orphan needle on %s after replica failure: %v",
							peer, delErr)
					}
				}
			}

			stats.VolumeServerHandlerCounter.WithLabelValues(stats.ErrorWriteToReplicas).Inc()
			stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpWrite, stats.ReplicationFailure).Inc()
			reason := classifyReplicationError(err)
			stats.VolumeServerReplicationFailures.WithLabelValues(stats.ReplicationOpWrite, reason).Inc()
			err = fmt.Errorf("failed to write to replicas for volume %d: %v", volumeId, err)
			if !IsReplicaStoragePressureError(err) && !IsReplicaPeerDownError(err) {
				glog.V(0).Infoln(err)
			}
			return false, err
		}
		stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpWrite, stats.ReplicationSuccess).Inc()
	}
	return
}

// ReplicatedDelete deletes a needle from the local volume and sends delete
// requests to all remote replica locations. Replica deletes use
// context.Background() so that a client disconnect does not orphan replica
// deletes.
func ReplicatedDelete(masterFn operation.GetMasterFn, grpcDialOption pb.DialOption, store *storage.Store, volumeId needle.VolumeId, n *needle.Needle, r *http.Request) (size types.Size, err error) {

	//check JWT
	jwt := security.GetJwt(r)

	var remoteLocations []operation.Location
	if r.FormValue("type") != "replicate" {
		remoteLocations, err = GetWritableRemoteReplications(store, grpcDialOption, volumeId, masterFn)
		if err != nil {
			glog.V(0).Infoln(err)
			return
		}
	}

	replicaCount := len(remoteLocations)

	if replicaCount > 0 {
		// Record replication duration and operation counter for delete
		defer func(t time.Time) {
			stats.VolumeServerReplicationHistogram.WithLabelValues(stats.ReplicationOpDelete).Observe(time.Since(t).Seconds())
			if err != nil {
				stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpDelete, stats.ReplicationFailure).Inc()
			} else {
				stats.VolumeServerReplicationCounter.WithLabelValues(stats.ReplicationOpDelete, stats.ReplicationSuccess).Inc()
			}
		}(time.Now())
	}

	size, err = store.DeleteVolumeNeedle(volumeId, n)
	if err != nil {
		glog.V(0).Infoln("delete error:", err)
		return
	}

	// Observe replication targets histogram for all operations (including zero)
	stats.VolumeServerReplicationTargets.Observe(float64(replicaCount))

	if replicaCount > 0 { //send to other replica locations
		// background, not r.Context(): a client disconnect must not orphan replica deletes
		if err = DistributedOperation(context.Background(), remoteLocations, func(ctx context.Context, location operation.Location) error {
			return util_http.Delete("http://"+location.Url+r.URL.Path+"?type=replicate", string(jwt))
		}); err != nil {
			reason := classifyReplicationError(err)
			stats.VolumeServerReplicationFailures.WithLabelValues(stats.ReplicationOpDelete, reason).Inc()
			size = 0
		}
	}
	return
}

type DistributedOperationResult map[string]error

func (dr DistributedOperationResult) Error() error {
	var errs []string
	for k, v := range dr {
		if v != nil {
			errs = append(errs, fmt.Sprintf("[%s]: %v", k, v))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.New(strings.Join(errs, "\n"))
}

type RemoteResult struct {
	Host  string
	Error error
}

func DistributedOperation(ctx context.Context, locations []operation.Location, op func(ctx context.Context, location operation.Location) error) error {
	length := len(locations)
	if length == 0 {
		return nil
	}

	// cancel outstanding replica ops once the outcome is decided
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// buffered so a straggler (e.g. a replica stalled on a TCP dial timeout) can
	// still deliver its result and exit after we have already returned.
	resultCh := make(chan RemoteResult, length)
	for _, location := range locations {
		go func(location operation.Location) {
			resultCh <- RemoteResult{location.Url, op(ctx, location)}
		}(location)
	}

	ret := DistributedOperationResult(make(map[string]error))
	for i := 0; i < length; i++ {
		result := <-resultCh
		ret[result.Host] = result.Error
		if result.Error != nil {
			// fail fast on the first error instead of waiting for slow replicas
			return ret.Error()
		}
	}
	return ret.Error()
}

func GetWritableRemoteReplications(s *storage.Store, grpcDialOption pb.DialOption, volumeId needle.VolumeId, masterFn operation.GetMasterFn) (remoteLocations []operation.Location, err error) {
	return getWritableRemoteReplicationsCtx(context.Background(), s, grpcDialOption, volumeId, masterFn)
}

func getWritableRemoteReplicationsCtx(ctx context.Context, s *storage.Store, grpcDialOption pb.DialOption, volumeId needle.VolumeId, masterFn operation.GetMasterFn) (remoteLocations []operation.Location, err error) {
	v := s.GetVolume(volumeId)
	if v != nil && v.ReplicaPlacement.GetCopyCount() == 1 {
		return
	}

	// not on local store, or has replications
	lookupResult, lookupErr := operation.LookupVolumeIdCtx(ctx, masterFn, grpcDialOption, volumeId.String())
	if lookupErr != nil {
		err = fmt.Errorf("replicating lookup failed for %d: %v", volumeId, lookupErr)
		return
	}
	if lookupResult == nil {
		err = fmt.Errorf("replicating lookup returned no locations for volume %d", volumeId)
		return
	}
	if lookupResult.Error != "" {
		err = fmt.Errorf("replicating lookup failed for %d: %s", volumeId, lookupResult.Error)
		return
	}

	selfUrl := ""
	if v != nil {
		selfUrl = util.JoinHostPort(s.Ip, s.Port)
	}
	remoteLocations = deduplicateRemoteLocations(lookupResult.Locations, selfUrl)

	if v != nil {
		// has one local and requires copyCount-1 distinct remote replications
		copyCount := v.ReplicaPlacement.GetCopyCount()
		requiredRemote := max(0, copyCount-1)
		if len(remoteLocations) < requiredRemote || len(lookupResult.Locations) < copyCount {
			err = fmt.Errorf("insufficient writable replicas for volume %d: have %d distinct remote replicas + 1 local, require %d copies",
				volumeId, len(remoteLocations), copyCount)
		}
	} else if len(remoteLocations) == 0 {
		err = fmt.Errorf("insufficient writable replicas for volume %d: 0 remote replicas found", volumeId)
	}

	return
}

// classifyReplicationError maps a Go error to a bounded-cardinality failure
// reason label for the replication_failures_total metric. Returns an empty
// string for nil errors.
func classifyReplicationError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return stats.FailureTimeout
	}
	if errors.Is(err, context.Canceled) {
		return stats.FailureContextCancelled
	}
	errStr := err.Error()
	if strings.Contains(errStr, "connection refused") {
		return stats.FailureConnectionRefused
	}
	return stats.FailureServerError
}

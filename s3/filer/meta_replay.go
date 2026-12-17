package filer

import (
	"context"
	"errors"
	"sync"
	"time"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/util"
)

const (
	replayTombstoneTTL        = 10 * time.Minute
	replayTombstoneMaxEntries = 65536
)

// ReplayTracker remembers recent delete timestamps across concurrent peer
// replay streams so an older create/overwrite replayed from one peer cannot
// resurrect an entry already deleted by a newer event from another peer.
type ReplayTracker struct {
	applyMu sync.Mutex // serializes check-then-apply across concurrent peer streams
	mu      sync.Mutex
	deletes map[util.FullPath]int64 // path -> latest delete event TsNs
}

func NewReplayTracker() *ReplayTracker {
	return &ReplayTracker{
		deletes: make(map[util.FullPath]int64),
	}
}

func (rt *ReplayTracker) recordDelete(path util.FullPath, tsNs int64) {
	if rt == nil || tsNs <= 0 {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if prev, ok := rt.deletes[path]; !ok || tsNs > prev {
		rt.deletes[path] = tsNs
	}
	if len(rt.deletes) > replayTombstoneMaxEntries {
		cutoff := time.Now().Add(-replayTombstoneTTL).UnixNano()
		for k, v := range rt.deletes {
			if v < cutoff {
				delete(rt.deletes, k)
			}
		}
		// If still over cap after TTL pruning, drop oldest half via simple pass.
		if len(rt.deletes) > replayTombstoneMaxEntries {
			for k := range rt.deletes {
				delete(rt.deletes, k)
				if len(rt.deletes) <= replayTombstoneMaxEntries/2 {
					break
				}
			}
		}
	}
}

func (rt *ReplayTracker) deletedAfter(path util.FullPath, eventTsNs int64) bool {
	if rt == nil || eventTsNs <= 0 {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	delTs, ok := rt.deletes[path]
	return ok && delTs > eventTsNs
}

func (rt *ReplayTracker) clearIfNewer(path util.FullPath, eventTsNs int64) {
	if rt == nil || eventTsNs <= 0 {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if delTs, ok := rt.deletes[path]; ok && eventTsNs >= delTs {
		delete(rt.deletes, path)
	}
}

// entryVersionNs returns the latest nanosecond modification timestamp recorded
// on entry (max of Mtime and Ctime).
func entryVersionNs(e *Entry) int64 {
	if e == nil {
		return 0
	}
	ts := e.Attr.Mtime.UnixNano()
	if c := e.Attr.Ctime.UnixNano(); c > ts {
		ts = c
	}
	return ts
}

// isStaleAgainstExisting returns true when the local store already holds an
// entry at path that is strictly newer than the replayed event.
func isStaleAgainstExisting(ctx context.Context, filerStore FilerStore, path util.FullPath, eventTsNs int64) (bool, error) {
	if eventTsNs <= 0 {
		return false, nil
	}
	existing, err := filerStore.FindEntry(ctx, path)
	if err != nil {
		if errors.Is(err, filer_pb.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return entryVersionNs(existing) > eventTsNs, nil
}

func Replay(filerStore FilerStore, resp *filer_pb.SubscribeMetadataResponse) error {
	return ReplayWithTracker(filerStore, resp, nil)
}

func ReplayWithTracker(filerStore FilerStore, resp *filer_pb.SubscribeMetadataResponse, tracker *ReplayTracker) error {
	if tracker != nil {
		tracker.applyMu.Lock()
		defer tracker.applyMu.Unlock()
	}
	ctx := context.Background()
	message := resp.EventNotification
	if message == nil {
		return nil
	}

	var oldPath util.FullPath
	if message.OldEntry != nil {
		oldPath = util.NewFullPath(resp.Directory, message.OldEntry.Name)
	}

	var newPath util.FullPath
	var newEntry *Entry
	if message.NewEntry != nil {
		dir := resp.Directory
		if message.NewParentPath != "" {
			dir = message.NewParentPath
		}
		newPath = util.NewFullPath(dir, message.NewEntry.Name)
		newEntry = FromPbEntry(dir, message.NewEntry)
	}

	// Effective timestamp of the replayed event (nanoseconds).
	eventTsNs := resp.TsNs
	if newEntry != nil {
		if nts := entryVersionNs(newEntry); nts > eventTsNs {
			eventTsNs = nts
		}
	}

	// Same-path overwrite: check tombstones and staleness BEFORE deleting so a
	// replayed older update can never clobber a newer write or resurrect a
	// newer delete.
	if message.OldEntry != nil && message.NewEntry != nil && oldPath == newPath {
		if tracker.deletedAfter(newPath, eventTsNs) {
			glog.V(2).Infof("skipping stale replay overwrite %v shadowed by newer delete (eventTs=%v)", newPath, time.Unix(0, eventTsNs))
			return nil
		}
		stale, err := isStaleAgainstExisting(ctx, filerStore, newPath, eventTsNs)
		if err != nil {
			return err
		}
		if stale {
			glog.V(2).Infof("skipping stale replay overwrite %v (eventTs=%v)", newPath, time.Unix(0, eventTsNs))
			return nil
		}
		if err := filerStore.DeleteEntry(ctx, oldPath); err != nil {
			return err
		}
		tracker.clearIfNewer(newPath, eventTsNs)
		return filerStore.InsertEntry(ctx, newEntry)
	}

	if message.OldEntry != nil {
		deleteTsNs := resp.TsNs
		if deleteTsNs <= 0 {
			deleteTsNs = entryVersionNs(FromPbEntry(resp.Directory, message.OldEntry))
		}
		stale, err := isStaleAgainstExisting(ctx, filerStore, oldPath, deleteTsNs)
		if err != nil {
			return err
		}
		if stale {
			glog.V(2).Infof("skipping stale replay delete %v (eventTs=%v)", oldPath, time.Unix(0, deleteTsNs))
		} else {
			glog.V(4).Infof("deleting %v", oldPath)
			if err := filerStore.DeleteEntry(ctx, oldPath); err != nil {
				return err
			}
			tracker.recordDelete(oldPath, deleteTsNs)
		}
	}

	if message.NewEntry != nil {
		if tracker.deletedAfter(newPath, eventTsNs) {
			glog.V(2).Infof("skipping stale replay create %v shadowed by newer delete (eventTs=%v)", newPath, time.Unix(0, eventTsNs))
			return nil
		}
		stale, err := isStaleAgainstExisting(ctx, filerStore, newPath, eventTsNs)
		if err != nil {
			return err
		}
		if stale {
			glog.V(2).Infof("skipping stale replay create %v (eventTs=%v)", newPath, time.Unix(0, eventTsNs))
			return nil
		}
		glog.V(4).Infof("creating %v", newPath)
		tracker.clearIfNewer(newPath, eventTsNs)
		if err := filerStore.InsertEntry(ctx, newEntry); err != nil {
			return err
		}
	}

	return nil
}

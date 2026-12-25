package operation

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/s3/s3/glog"
)

// An upload that one volume cannot take moves on to another. With three servers
// and two copies of each volume, two assignments in three touch any one server:
// 16 tries all land there once in (2/3)^16, about 1 in 650, and the pauses
// between them add up to under 12s. A try that reaches nobody costs
// attemptTimeout, so the window leaves room for two of those and outlasts the
// 20s after which the master stops assigning an absent server's volumes.
const (
	maxUploadTries    = 16
	uploadRetryWindow = 45 * time.Second
)

// ReplicaTimeout is how long one replica write of n bytes may take: long enough
// to ride out a stalled disk, short enough to give up on a silent peer.
func ReplicaTimeout(n int) time.Duration {
	return 15*time.Second + time.Duration(n)*time.Second/(4<<20)
}

// attemptTimeout is how long one upload of n bytes to one volume may take. It
// outlasts ReplicaTimeout, so the volume server answers before the uploader
// gives up on it.
func attemptTimeout(n int) time.Duration {
	return ReplicaTimeout(n) + 5*time.Second
}

// volumeSearch remembers what one upload has learned about volumes and servers.
type volumeSearch struct {
	full   map[string]bool // volumes that refused for lack of space or as read only
	failed map[string]bool // volumes that could not take the write
	down   map[string]bool // servers that did not answer
	last   error           // the last answer to an upload
}

func newVolumeSearch() *volumeSearch {
	return &volumeSearch{full: map[string]bool{}, failed: map[string]bool{}, down: map[string]bool{}}
}

// serverOf is the host:port of an assignment's Url, which is either that already
// or the whole upload address of one file.
func serverOf(url string) string {
	if _, rest, found := strings.Cut(url, "://"); found {
		url = rest
	}
	server, _, _ := strings.Cut(url, "/")
	return server
}

// try assigns once and uploads to what was assigned. again reports whether
// another volume may fare better.
func (s *volumeSearch) try(ctx context.Context, size int,
	assign func(context.Context) (*AssignResult, error),
	upload func(context.Context, *AssignResult) (*UploadResult, error),
) (assigned *AssignResult, result *UploadResult, again bool, err error) {
	if assigned, err = assign(ctx); err != nil {
		return nil, nil, isAnotherVolumeErr(err), err
	}
	vid, _, _ := strings.Cut(assigned.Fid, ",")
	switch {
	case s.full[vid]:
		return nil, nil, false, fmt.Errorf("volume %s still unavailable: %w", vid, s.last)
	case s.failed[vid] || s.down[serverOf(assigned.Url)]:
		return nil, nil, true, fmt.Errorf("volume %s still unavailable: %w", vid, s.last)
	}

	attempt, cancel := context.WithTimeout(ctx, attemptTimeout(size))
	defer cancel()
	if result, err = upload(attempt, assigned); err == nil {
		return assigned, result, false, nil
	}
	if ctx.Err() != nil {
		return nil, nil, false, err
	}
	s.last = err

	var unsent *url.Error
	switch {
	case isVolumeFullErr(err):
		// Storage pressure on several volumes is the cluster's, not one
		// server's: stop instead of spreading the load over every volume.
		s.full[vid] = true
		return nil, nil, len(s.full) < maxDegradedVolumeRetries, err
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &unsent):
		s.failed[vid], s.down[serverOf(assigned.Url)] = true, true
		return nil, nil, true, err
	}
	s.failed[vid] = true
	return nil, nil, isAnotherVolumeErr(err), err
}

// UploadToVolume uploads size bytes to an assigned volume, taking further
// assignments while volumes cannot take the write. It returns the assignment
// that did. A volume server confirms only when every copy is written, so moving
// on never lowers durability.
func UploadToVolume(ctx context.Context, size int,
	assign func(context.Context) (*AssignResult, error),
	upload func(context.Context, *AssignResult) (*UploadResult, error),
) (*AssignResult, *UploadResult, error) {
	search := newVolumeSearch()
	start := time.Now()
	for try := 1; ; try++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		assigned, result, again, err := search.try(ctx, size, assign, upload)
		if err == nil {
			return assigned, result, nil
		}
		if !again || try == maxUploadTries || time.Since(start) >= uploadRetryWindow {
			return nil, nil, err
		}
		glog.V(1).InfofCtx(ctx, "upload try %d, moving to another volume: %v", try, err)
		pause := time.NewTimer(min(50*time.Millisecond<<(try-1), time.Second))
		select {
		case <-ctx.Done():
			pause.Stop()
			return nil, nil, ctx.Err()
		case <-pause.C:
		}
	}
}

// isAnotherVolumeErr reports an error that says nothing against the next volume.
func isAnotherVolumeErr(err error) bool {
	msg := err.Error()
	for _, pattern := range uploadRetryableAssignErrList {
		if strings.Contains(msg, pattern) {
			return true
		}
	}
	return false
}

// isVolumeFullErr reports a volume that has no room or takes no writes.
func isVolumeFullErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "is read only") ||
		strings.Contains(msg, "no space left") ||
		strings.Contains(msg, "disk space") ||
		strings.Contains(msg, "read-only file system")
}

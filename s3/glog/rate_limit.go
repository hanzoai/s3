package glog

import (
	"fmt"
	"sync"
	"time"
)

// ErrorRateLimitWindow bounds repeated identical warning/error log emissions per
// call-site signature (severity + file + line) to at most once per window.
// Zero disables rate limiting. Defaults to 1s so retry/storage storms cannot
// fill disk with identical error lines.
var (
	errorRateLimitMu     sync.Mutex
	errorRateLimitWindow = time.Second
	errorRateLimitSeen   = make(map[string]*errorRateEntry)
)

type errorRateEntry struct {
	last       time.Time
	suppressed uint64
}

// SetErrorRateLimitWindow sets the per-signature suppression window for
// Warning/Error logs (<=0 disables suppression) and clears prior state.
func SetErrorRateLimitWindow(d time.Duration) {
	errorRateLimitMu.Lock()
	errorRateLimitWindow = d
	clear(errorRateLimitSeen)
	errorRateLimitMu.Unlock()
}

// allowErrorLog checks whether a Warning/Error at (severity, file, line) may
// be emitted now. When suppressed, it returns (false, 0). When allowed after
// previous suppressions, it returns (true, suppressedCount).
func allowErrorLog(s severity, file string, line int) (bool, uint64) {
	if s != warningLog && s != errorLog {
		return true, 0
	}
	errorRateLimitMu.Lock()
	defer errorRateLimitMu.Unlock()
	w := errorRateLimitWindow
	if w <= 0 {
		return true, 0
	}
	now := timeNow()
	sig := fmt.Sprintf("%d:%s:%d", s, file, line)
	if ent, ok := errorRateLimitSeen[sig]; ok {
		if now.Sub(ent.last) < w {
			ent.suppressed++
			return false, 0
		}
		sup := ent.suppressed
		ent.last = now
		ent.suppressed = 0
		return true, sup
	}
	if len(errorRateLimitSeen) >= 4096 {
		for k, v := range errorRateLimitSeen {
			if now.Sub(v.last) > 5*time.Minute {
				delete(errorRateLimitSeen, k)
			}
		}
	}
	errorRateLimitSeen[sig] = &errorRateEntry{last: now}
	return true, 0
}

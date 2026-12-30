package util

import (
	"fmt"
	"math"
	"time"
)

// PressureTier classifies filesystem utilization and growth urgency into the
// six adaptive storage pressure levels. Warnings at TierWarning (default 95%)
// restrict new volume allocations without forcing existing production volumes
// read-only; only TierEmergency (default 99%+ or reserve/exhaustion breach)
// forces existing volumes read-only.
type PressureTier int32

const (
	TierNormal    PressureTier = iota // 0–85%: normal operation
	TierMonitor                       // 85–90%: background monitoring
	TierElevate                       // 90–95%: defer disposable workloads
	TierWarning                       // 95–97%: warn, safe reclaim, restrict new allocations
	TierCritical                      // 97–99%: throttle nonessential writes & replica allocations
	TierEmergency                     // 99%+ or emergency reserve/TTE breach: force read-only protection
)

func (t PressureTier) String() string {
	switch t {
	case TierNormal:
		return "normal"
	case TierMonitor:
		return "monitor"
	case TierElevate:
		return "elevate"
	case TierWarning:
		return "warning"
	case TierCritical:
		return "critical"
	case TierEmergency:
		return "emergency"
	default:
		return fmt.Sprintf("tier(%d)", int32(t))
	}
}

// StoragePolicy defines adaptive storage thresholds with percentage bands,
// absolute free-space reserves, EWMA growth-rate time-to-exhaustion (TTE)
// overrides, and hysteresis margins so boundary oscillation cannot flap.
type StoragePolicy struct {
	MonitorUsedPct        float64
	ElevateUsedPct        float64
	WarnUsedPct           float64
	CriticalUsedPct       float64
	EmergencyUsedPct      float64
	HysteresisPct         float64
	WarnReserveBytes      uint64 // absolute headroom below which TierWarning triggers regardless of %
	EmergencyReserveBytes uint64 // absolute headroom below which TierEmergency triggers regardless of %
	WarnTTE               time.Duration
	CriticalTTE           time.Duration
	EmergencyTTE          time.Duration
}

// DefaultStoragePolicy returns the adaptive production policy:
//   - 0–85% Normal, 85–90% Monitor, 90–95% Elevate, 95–97% Warning,
//     97–99% Critical, 99%+ Emergency
//   - Absolute reserves (capped proportionally on small disks < 256 GiB)
//   - Early warning/escalation when EWMA growth predicts exhaustion soon
//   - 2% percentage / 5% byte hysteresis on recovery
func DefaultStoragePolicy() StoragePolicy {
	return StoragePolicy{
		MonitorUsedPct:        85.0,
		ElevateUsedPct:        90.0,
		WarnUsedPct:           95.0,
		CriticalUsedPct:       97.0,
		EmergencyUsedPct:      99.0,
		HysteresisPct:         2.0,
		WarnReserveBytes:      50 << 30, // 50 GiB
		EmergencyReserveBytes: 20 << 30, // 20 GiB
		WarnTTE:               2 * time.Hour,
		CriticalTTE:           30 * time.Minute,
		EmergencyTTE:          15 * time.Minute,
	}
}

// effectiveReserves scales default byte reserves proportionally on small disks
// (e.g. a 100 GiB / 128 GiB test or edge disk) so a 128 GiB disk does not
// falsely enter TierEmergency with 19 GiB (15%) free unless MinFreeSpace asks.
func (p StoragePolicy) effectiveReserves(totalBytes uint64, minFree MinFreeSpace) (warnBytes, emergBytes uint64) {
	warnBytes = p.WarnReserveBytes
	emergBytes = p.EmergencyReserveBytes
	if totalBytes > 0 {
		// On disks <= 256 GiB, cap default reserves to 5% (warn) and 1% (emergency)
		// unless an explicit AsBytes MinFreeSpace demands more.
		if totalBytes <= (256 << 30) {
			capWarn := totalBytes / 20   // 5% of disk
			capEmerg := totalBytes / 100 // 1% of disk
			if warnBytes > capWarn {
				warnBytes = capWarn
			}
			if emergBytes > capEmerg {
				emergBytes = capEmerg
			}
		}
		if minFree.Type == AsBytes && minFree.Bytes > 0 {
			if minFree.Bytes > warnBytes {
				warnBytes = minFree.Bytes
			}
			// Explicit byte threshold: emergency reserve is half of explicit threshold
			// floored at 1 GiB (or minFree.Bytes itself if small).
			half := minFree.Bytes / 2
			if half == 0 {
				half = minFree.Bytes
			}
			if half > emergBytes {
				emergBytes = half
			}
		}
	}
	return warnBytes, emergBytes
}

// GrowthTracker estimates smoothed disk consumption rate (bytes/sec) using an
// exponentially weighted moving average (alpha=0.35). Negative growth (space
// reclaimed) decays the positive growth rate quickly so alarms clear promptly.
type GrowthTracker struct {
	initialized bool
	lastFree    uint64
	lastTime    time.Time
	bytesPerSec float64
}

// Update records a new freeBytes observation at now and returns the smoothed
// consumption rate in bytes/sec (positive = consuming disk, 0 = stable/reclaiming).
func (g *GrowthTracker) Update(freeBytes uint64, now time.Time) float64 {
	if g == nil {
		return 0
	}
	if !g.initialized {
		g.initialized = true
		g.lastFree = freeBytes
		g.lastTime = now
		return g.bytesPerSec
	}
	dt := now.Sub(g.lastTime).Seconds()
	if dt <= 0 {
		return g.bytesPerSec
	}
	const alpha = 0.35
	var sample float64
	if freeBytes < g.lastFree {
		sample = float64(g.lastFree-freeBytes) / dt
	} else {
		sample = 0
	}
	if g.bytesPerSec == 0 {
		g.bytesPerSec = sample
	} else {
		g.bytesPerSec = alpha*sample + (1-alpha)*g.bytesPerSec
	}
	if g.bytesPerSec < 1 || math.IsNaN(g.bytesPerSec) || math.IsInf(g.bytesPerSec, 0) {
		g.bytesPerSec = 0
	}
	g.lastFree = freeBytes
	g.lastTime = now
	return g.bytesPerSec
}

// Rate returns the latest smoothed consumption rate in bytes/sec.
func (g *GrowthTracker) Rate() float64 {
	if g == nil {
		return 0
	}
	return g.bytesPerSec
}

// PressureAssessment is the result of evaluating storage capacity and growth.
type PressureAssessment struct {
	Tier              PressureTier
	UsedPercent       float64
	FreePercent       float64
	FreeBytes         uint64
	TotalBytes        uint64
	WarnReserveBytes  uint64
	EmergReserveBytes uint64
	GrowthBytesPerSec float64
	TTESeconds        float64 // math.Inf(1) when not growing
	RestrictNewAlloc  bool    // tier >= TierWarning (default 95%+)
	ThrottleNonEssent bool    // tier >= TierCritical (default 97%+)
	ForceReadOnly     bool    // tier >= TierEmergency (default 99%+ or reserve/TTE emergency)
	Description       string
}

// maxTTESeconds is the largest whole-second float64 that converts to
// time.Duration (and survives Round(time.Second)) without overflowing int64.
const maxTTESeconds = float64(math.MaxInt64/int64(time.Second) - 1)

// durationFromTTESeconds safely converts a time-to-exhaustion in seconds to
// time.Duration without int64 overflow. Non-finite, negative, or values
// exceeding ~292 years clamp to math.MaxInt64 so they never wrap to
// math.MinInt64 and falsely trigger emergency TTE thresholds.
func durationFromTTESeconds(tteSecs float64) time.Duration {
	if math.IsNaN(tteSecs) || math.IsInf(tteSecs, 0) || tteSecs < 0 || tteSecs >= maxTTESeconds {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(tteSecs * float64(time.Second))
}

// Evaluate computes the current PressureTier using percentage utilization,
// absolute free-space reserves, EWMA time-to-exhaustion, and hysteresis from
// prevTier so disks hovering near boundaries never oscillate.
func (p StoragePolicy) Evaluate(
	freeBytes, totalBytes uint64,
	freePercent float32,
	minFree MinFreeSpace,
	prevTier PressureTier,
	tracker *GrowthTracker,
	now time.Time,
) PressureAssessment {
	freePct := float64(freePercent)
	if totalBytes > 0 {
		freePct = (float64(freeBytes) / float64(totalBytes)) * 100.0
	}
	if freePct < 0 {
		freePct = 0
	}
	if freePct > 100 {
		freePct = 100
	}
	usedPct := 100.0 - freePct

	warnReserve, emergReserve := p.effectiveReserves(totalBytes, minFree)

	// Allow an explicit MinFreeSpacePercent > 5% to raise WarnUsedPct and
	// EmergencyUsedPct earlier (mirroring AsBytes where emergReserve = Bytes/2),
	// without changing the default 95%/99% behavior at <= 5%.
	warnUsedPct := p.WarnUsedPct
	emergUsedPct := p.EmergencyUsedPct
	if minFree.Type == AsPercent && minFree.Percent > 5 {
		if candidate := 100.0 - float64(minFree.Percent); candidate < warnUsedPct {
			warnUsedPct = candidate
		}
		if emergCandidate := 100.0 - float64(minFree.Percent)/2.0; emergCandidate < emergUsedPct {
			emergUsedPct = emergCandidate
		}
	}

	rate := 0.0
	if tracker != nil {
		rate = tracker.Update(freeBytes, now)
	}
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		rate = 0
	}
	tteSecs := math.Inf(1)
	if rate > 0 {
		tteSecs = float64(freeBytes) / rate
		if math.IsNaN(tteSecs) || math.IsInf(tteSecs, 0) || tteSecs < 0 {
			tteSecs = math.Inf(1)
		}
	}

	rawTier := TierNormal
	switch {
	case usedPct >= emergUsedPct || (emergReserve > 0 && freeBytes < emergReserve):
		rawTier = TierEmergency
	case usedPct >= p.CriticalUsedPct:
		rawTier = TierCritical
	case usedPct >= warnUsedPct || (warnReserve > 0 && freeBytes < warnReserve):
		rawTier = TierWarning
	case usedPct >= p.ElevateUsedPct:
		rawTier = TierElevate
	case usedPct >= p.MonitorUsedPct:
		rawTier = TierMonitor
	}

	// Escalate early if rapid disk growth predicts exhaustion before WarnTTE/EmergencyTTE.
	if rate > 0 && !math.IsNaN(tteSecs) && !math.IsInf(tteSecs, 0) && tteSecs >= 0 && tteSecs < maxTTESeconds {
		tte := durationFromTTESeconds(tteSecs)
		switch {
		case p.EmergencyTTE > 0 && tte <= p.EmergencyTTE && rawTier < TierEmergency:
			rawTier = TierEmergency
		case p.CriticalTTE > 0 && tte <= p.CriticalTTE && rawTier < TierCritical:
			rawTier = TierCritical
		case p.WarnTTE > 0 && tte <= p.WarnTTE && rawTier < TierWarning:
			rawTier = TierWarning
		}
	}

	tier := rawTier
	if prevTier > rawTier {
		// Step down only if utilization AND reserves have cleared the hysteresis
		// margin below each tier's entry boundary.
		tier = applyHysteresisDown(prevTier, rawTier, usedPct, freeBytes, warnUsedPct, emergUsedPct, warnReserve, emergReserve, p)
	}

	restrictAlloc := tier >= TierWarning
	throttle := tier >= TierCritical
	forceRO := tier >= TierEmergency

	tteDesc := "inf"
	if !math.IsNaN(tteSecs) && !math.IsInf(tteSecs, 0) && tteSecs >= 0 && tteSecs < maxTTESeconds {
		tteDesc = durationFromTTESeconds(tteSecs).Round(time.Second).String()
	}
	desc := fmt.Sprintf("tier=%s used=%.2f%% free=%s rate=%.1fMiB/s tte=%s alloc_restricted=%v read_only=%v",
		tier.String(), usedPct, BytesToHumanReadable(freeBytes), rate/(1024*1024), tteDesc, restrictAlloc, forceRO)

	return PressureAssessment{
		Tier:              tier,
		UsedPercent:       usedPct,
		FreePercent:       freePct,
		FreeBytes:         freeBytes,
		TotalBytes:        totalBytes,
		WarnReserveBytes:  warnReserve,
		EmergReserveBytes: emergReserve,
		GrowthBytesPerSec: rate,
		TTESeconds:        tteSecs,
		RestrictNewAlloc:  restrictAlloc,
		ThrottleNonEssent: throttle,
		ForceReadOnly:     forceRO,
		Description:       desc,
	}
}

func applyHysteresisDown(
	prevTier, rawTier PressureTier,
	usedPct float64,
	freeBytes uint64,
	warnUsedPct, emergUsedPct float64,
	warnReserve, emergReserve uint64,
	p StoragePolicy,
) PressureTier {
	h := p.HysteresisPct
	// Byte hysteresis (+5%) mirrors util.MinFreeSpace.IsLowWithHysteresis.
	emergRecoverBytes := emergReserve + emergReserve/20
	warnRecoverBytes := warnReserve + warnReserve/20

	t := prevTier
	for t > rawTier {
		var cleared bool
		switch t {
		case TierEmergency:
			cleared = usedPct < (emergUsedPct-h) && (emergReserve == 0 || freeBytes >= emergRecoverBytes)
		case TierCritical:
			cleared = usedPct < (p.CriticalUsedPct - h)
		case TierWarning:
			cleared = usedPct < (warnUsedPct-h) && (warnReserve == 0 || freeBytes >= warnRecoverBytes)
		case TierElevate:
			cleared = usedPct < (p.ElevateUsedPct - h)
		case TierMonitor:
			cleared = usedPct < (p.MonitorUsedPct - h)
		}
		if !cleared {
			break
		}
		t--
	}
	return t
}

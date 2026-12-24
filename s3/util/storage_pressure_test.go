package util

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestStoragePolicy_AdaptiveTiers4TBAnd128GB(t *testing.T) {
	policy := DefaultStoragePolicy()
	minFree := MinFreeSpace{Type: AsPercent, Percent: 5, Raw: "5"}
	now := time.Unix(1_700_000_000, 0)

	const tiB4 uint64 = 4 << 40
	const giB128 uint64 = 128 << 30

	cases := []struct {
		name         string
		total        uint64
		usedPct      float64
		wantTier     PressureTier
		wantRestrict bool
		wantThrottle bool
		wantReadOnly bool
	}{
		{"4TB_85pct", tiB4, 85.0, TierMonitor, false, false, false},
		{"4TB_90pct", tiB4, 90.0, TierElevate, false, false, false},
		{"4TB_95pct", tiB4, 95.0, TierWarning, true, false, false},
		{"4TB_97pct", tiB4, 97.0, TierCritical, true, true, false},
		{"4TB_99pct", tiB4, 99.0, TierEmergency, true, true, true},
		// 128 GB disk: 95% = 6.4 GiB free (> proportional reserve 1.28 GiB) -> Warning, NOT Emergency
		{"128GB_85pct", giB128, 85.0, TierMonitor, false, false, false},
		{"128GB_90pct", giB128, 90.0, TierElevate, false, false, false},
		{"128GB_95pct", giB128, 95.0, TierWarning, true, false, false},
		// On 128 GB disk, 97% used leaves 3.84 GiB free (< proportional 5% warnReserve=6.4GiB; >= 1.28GiB emergReserve) -> Critical, NOT ReadOnly
		{"128GB_97pct", giB128, 97.0, TierCritical, true, true, false},
		{"128GB_99pct", giB128, 99.2, TierEmergency, true, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			freePct := float32(100.0 - tc.usedPct)
			freeBytes := uint64(float64(tc.total) * float64(freePct) / 100.0)
			got := policy.Evaluate(freeBytes, tc.total, freePct, minFree, TierNormal, nil, now)
			if got.Tier != tc.wantTier {
				t.Fatalf("got tier=%s want=%s (%s)", got.Tier, tc.wantTier, got.Description)
			}
			if got.RestrictNewAlloc != tc.wantRestrict || got.ThrottleNonEssent != tc.wantThrottle || got.ForceReadOnly != tc.wantReadOnly {
				t.Fatalf("flags mismatch: restrict=%v (want %v) throttle=%v (want %v) ro=%v (want %v) [%s]",
					got.RestrictNewAlloc, tc.wantRestrict, got.ThrottleNonEssent, tc.wantThrottle, got.ForceReadOnly, tc.wantReadOnly, got.Description)
			}
		})
	}
}

func TestStoragePolicy_HysteresisNoFlapping(t *testing.T) {
	policy := DefaultStoragePolicy()
	minFree := MinFreeSpace{Type: AsPercent, Percent: 5, Raw: "5"}
	now := time.Unix(1_700_000_000, 0)
	total := uint64(4 << 40) // 4 TiB

	// Enter Emergency at 99.1% used (0.9% free)
	a1 := policy.Evaluate(uint64(float64(total)*0.009), total, 0.9, minFree, TierNormal, nil, now)
	if a1.Tier != TierEmergency || !a1.ForceReadOnly {
		t.Fatalf("expected TierEmergency at 99.1%%, got %+v", a1)
	}

	// Recover slightly to 98.5% used -> inside 2% hysteresis of 99% (must recover below 97%) -> stays Emergency
	a2 := policy.Evaluate(uint64(float64(total)*0.015), total, 1.5, minFree, a1.Tier, nil, now.Add(time.Minute))
	if a2.Tier != TierEmergency || !a2.ForceReadOnly {
		t.Fatalf("expected hysteresis to hold TierEmergency at 98.5%%, got %+v", a2)
	}

	// Recover to 96.5% used (3.5% free = 143 GiB free): clears Emergency hysteresis (99-2=97), stays Critical (since 97-2=95)
	// Crucially, existing volumes become writable again while new allocations remain restricted!
	a3 := policy.Evaluate(uint64(float64(total)*0.035), total, 3.5, minFree, a2.Tier, nil, now.Add(2*time.Minute))
	if a3.Tier != TierCritical || a3.ForceReadOnly || !a3.RestrictNewAlloc {
		t.Fatalf("expected TierCritical (writable existing volumes, restricted new alloc) at 96.5%%, got %+v", a3)
	}

	// Recover to 92.5% used (7.5% free = 307 GiB free): clears Critical & Warning hysteresis (95-2=93), steps down to Elevate
	a4 := policy.Evaluate(uint64(float64(total)*0.075), total, 7.5, minFree, a3.Tier, nil, now.Add(3*time.Minute))
	if a4.Tier != TierElevate || a4.RestrictNewAlloc || a4.ForceReadOnly {
		t.Fatalf("expected TierElevate (writable and allocatable) at 92.5%%, got %+v", a4)
	}
}

func TestStoragePolicy_GrowthRateEarlyWarning(t *testing.T) {
	policy := DefaultStoragePolicy()
	minFree := MinFreeSpace{Type: AsPercent, Percent: 5, Raw: "5"}
	const total uint64 = 1 << 40 // 1 TiB
	tracker := &GrowthTracker{}
	t0 := time.Unix(1_700_000_000, 0)

	// Start at 80% used (200 GiB free)
	startFree := uint64(200 << 30)
	_ = policy.Evaluate(startFree, total, 20.0, minFree, TierNormal, tracker, t0)

	// Burn 50 GiB over 100s (~512 MiB/s -> TTE for remaining 150 GiB is ~300s < EmergencyTTE 15m)
	nextFree := uint64(150 << 30)
	a := policy.Evaluate(nextFree, total, 15.0, minFree, TierNormal, tracker, t0.Add(100*time.Second))
	if a.Tier != TierEmergency || !a.ForceReadOnly {
		t.Fatalf("expected growth rate (~512 MiB/s, TTE~5m) to trigger early TierEmergency even at 85%% used; got %s (%s)", a.Tier, a.Description)
	}
}

func TestDurationFromTTESeconds_NoOverflow(t *testing.T) {
	if got := durationFromTTESeconds(0); got != 0 {
		t.Fatalf("expected 0, got %v", got)
	}
	if got := durationFromTTESeconds(900); got != 15*time.Minute {
		t.Fatalf("expected 15m, got %v", got)
	}

	overflowInputs := []float64{
		maxTTESeconds,
		maxTTESeconds * 2,
		float64(792<<30) / 50.0,   // ~1.7e10s: real s3-1 slow write overflow case
		float64(792<<30) / 1e-12,  // ~8.5e23s: tiny positive rate
		math.Inf(1),
		math.Inf(-1),
		math.NaN(),
		-1.0,
	}
	for _, secs := range overflowInputs {
		got := durationFromTTESeconds(secs)
		if got != time.Duration(math.MaxInt64) {
			t.Fatalf("durationFromTTESeconds(%g) = %v, want math.MaxInt64", secs, got)
		}
		if got <= 0 {
			t.Fatalf("durationFromTTESeconds(%g) wrapped non-positive: %v", secs, got)
		}
	}
}

func TestStoragePolicy_TTEOverflowGuard(t *testing.T) {
	policy := DefaultStoragePolicy()
	minFree := MinFreeSpace{Type: AsPercent, Percent: 5, Raw: "5"}
	now := time.Unix(1_700_000_000, 0)

	// Reproduces s3-1 (evo): ~1585 GiB total, ~792.57 GiB free (50.01% used).
	const total uint64 = 1585 << 30
	const free uint64 = 792 << 30

	cases := []struct {
		name string
		rate float64
	}{
		{"rate_zero", 0},
		{"tiny_positive_1e-12", 1e-12},
		{"slow_positive_50Bps", 50.0},
		{"negative_rate", -1024.0},
		{"nan_rate", math.NaN()},
		{"pos_inf_rate", math.Inf(1)},
		{"neg_inf_rate", math.Inf(-1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Setting lastTime == now makes Update return bytesPerSec unchanged,
			// letting us directly test edge-case rates inside Evaluate.
			tracker := &GrowthTracker{
				initialized: true,
				lastFree:    free,
				lastTime:    now,
				bytesPerSec: tc.rate,
			}
			got := policy.Evaluate(free, total, 49.99, minFree, TierNormal, tracker, now)
			if got.Tier != TierNormal {
				t.Fatalf("rate=%g: got tier=%s want=normal (%s)", tc.rate, got.Tier, got.Description)
			}
			if got.ForceReadOnly || got.RestrictNewAlloc {
				t.Fatalf("rate=%g: unexpected restriction/RO: %s", tc.rate, got.Description)
			}
			if strings.Contains(got.Description, "tte=-") {
				t.Fatalf("rate=%g: negative TTE in description: %s", tc.rate, got.Description)
			}
			if !strings.Contains(got.Description, "tte=inf") {
				t.Fatalf("rate=%g: expected tte=inf in description, got: %s", tc.rate, got.Description)
			}
		})
	}

	// Genuine low-disk emergency must still force read-only protection.
	emergFree := uint64(10 << 30) // 10 GiB free (< 20 GiB emergency reserve, > 99% used)
	emerg := policy.Evaluate(emergFree, total, 0.63, minFree, TierNormal, nil, now)
	if emerg.Tier != TierEmergency || !emerg.ForceReadOnly || !emerg.RestrictNewAlloc {
		t.Fatalf("genuine low disk must trigger TierEmergency read_only=true; got %s", emerg.Description)
	}
}

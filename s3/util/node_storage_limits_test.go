package util

import (
	"testing"
	"time"
)

func TestParseMinFreeSpace_PercentSuffix(t *testing.T) {
	cases := []struct {
		in      string
		wantOK  bool
		wantPct float32
	}{
		{"15%", true, 15},
		{" 10% ", true, 10},
		{"5.5%", true, 5.5},
		{"0%", true, 0},
		{"100%", true, 100},
		{"101%", false, 0},
		{"-5%", false, 0},
		{"%", false, 0},
	}
	for _, tc := range cases {
		got, err := ParseMinFreeSpace(tc.in)
		if tc.wantOK != (err == nil) {
			t.Fatalf("ParseMinFreeSpace(%q): err=%v, wantOK=%v", tc.in, err, tc.wantOK)
		}
		if tc.wantOK && (got.Type != AsPercent || got.Percent != tc.wantPct) {
			t.Fatalf("ParseMinFreeSpace(%q) = %+v, want AsPercent %.2f", tc.in, got, tc.wantPct)
		}
	}
}

func TestResolveNodeStorageLimits_NodeNamePodNameAndHostname(t *testing.T) {
	env := map[string]string{
		"NODE_NAME":            "van",
		"POD_NAME":             "s3-2",
		EnvNodeVolumeMax:       "van=14,evo=40,dgx=90",
		EnvNodeMinFreeSpace:    "van=120GiB,evo=100GiB,dgx=150GiB",
		EnvNodeMaxStorage:      "van=400GiB,evo=900GiB,dgx=2000GiB",
	}
	lookup := func(k string) string { return env[k] }
	hostFn := func() (string, error) { return "unrelated.local", nil }

	got, err := ResolveNodeStorageLimits(NodeIdentityCandidates(lookup, hostFn), lookup)
	if err != nil {
		t.Fatalf("ResolveNodeStorageLimits(van): %v", err)
	}
	if !got.HasVolumeMax || got.VolumeMaxKey != "van" || got.VolumeMax != "14" {
		t.Fatalf("VolumeMax = (%v, %q, %q), want (true, van, 14)", got.HasVolumeMax, got.VolumeMaxKey, got.VolumeMax)
	}
	if !got.HasMinFreeSpace || got.MinFreeSpaceKey != "van" || got.MinFreeSpace != "120GiB" {
		t.Fatalf("MinFreeSpace = (%v, %q, %q), want (true, van, 120GiB)", got.HasMinFreeSpace, got.MinFreeSpaceKey, got.MinFreeSpace)
	}
	const want400GiB uint64 = 400 << 30
	if !got.HasMaxStorage || got.MaxStorageKey != "van" || got.MaxStorageBytes != want400GiB {
		t.Fatalf("MaxStorage = (%v, %q, %d), want (true, van, %d)", got.HasMaxStorage, got.MaxStorageKey, got.MaxStorageBytes, want400GiB)
	}

	// Pod-name match when NODE_NAME is unset (or does not match).
	envPod := map[string]string{
		"POD_NAME":          "s3-2",
		EnvNodeVolumeMax:    "s3-2=14,evo=40",
		EnvNodeMinFreeSpace: "s3-2=15%,evo=10%",
		EnvNodeMaxStorage:   "s3-2=350GiB",
	}
	lookupPod := func(k string) string { return envPod[k] }
	gotPod, err := ResolveNodeStorageLimits(NodeIdentityCandidates(lookupPod, hostFn), lookupPod)
	if err != nil {
		t.Fatalf("ResolveNodeStorageLimits(pod s3-2): %v", err)
	}
	if !gotPod.HasVolumeMax || gotPod.VolumeMaxKey != "s3-2" || gotPod.VolumeMax != "14" {
		t.Fatalf("pod VolumeMax = %+v", gotPod)
	}
	if !gotPod.HasMinFreeSpace || gotPod.MinFreeSpaceKey != "s3-2" || gotPod.MinFreeSpace != "15%" {
		t.Fatalf("pod MinFreeSpace = %+v", gotPod)
	}
	if !gotPod.HasMaxStorage || gotPod.MaxStorageBytes != (350<<30) {
		t.Fatalf("pod MaxStorage = %+v", gotPod)
	}

	// Hostname FQDN short-name fallback when both NODE_NAME and POD_NAME are empty.
	envHost := map[string]string{
		EnvNodeVolumeMax:    "evo=40;40",
		EnvNodeMinFreeSpace: "evo=10%;12%",
	}
	lookupHost := func(k string) string { return envHost[k] }
	evoHost := func() (string, error) { return "EVO.hanzo.internal", nil }
	gotHost, err := ResolveNodeStorageLimits(NodeIdentityCandidates(lookupHost, evoHost), lookupHost)
	if err != nil {
		t.Fatalf("ResolveNodeStorageLimits(hostname evo): %v", err)
	}
	if !gotHost.HasVolumeMax || gotHost.VolumeMax != "40,40" {
		t.Fatalf("hostname multi-dir VolumeMax = %+v, want 40,40", gotHost)
	}
	if !gotHost.HasMinFreeSpace || gotHost.MinFreeSpace != "10%,12%" {
		t.Fatalf("hostname multi-dir MinFreeSpace = %+v, want 10%%,12%%", gotHost)
	}

	// NODE_NAME takes precedence over POD_NAME when both exist in the map.
	envPrec := map[string]string{
		"NODE_NAME":      "van",
		"POD_NAME":       "s3-2",
		EnvNodeVolumeMax: "van=14,s3-2=99",
	}
	lookupPrec := func(k string) string { return envPrec[k] }
	gotPrec, err := ResolveNodeStorageLimits(NodeIdentityCandidates(lookupPrec, hostFn), lookupPrec)
	if err != nil {
		t.Fatalf("ResolveNodeStorageLimits(precedence): %v", err)
	}
	if gotPrec.VolumeMaxKey != "van" || gotPrec.VolumeMax != "14" {
		t.Fatalf("NODE_NAME precedence failed: got %+v", gotPrec)
	}

	// Unmatched node returns zero overrides with no error (falls back to globals).
	envUnmatched := map[string]string{
		"NODE_NAME":         "other-node",
		EnvNodeVolumeMax:    "van=14",
		EnvNodeMinFreeSpace: "van=120GiB",
		EnvNodeMaxStorage:   "van=400GiB",
	}
	lookupUn := func(k string) string { return envUnmatched[k] }
	gotUn, err := ResolveNodeStorageLimits(NodeIdentityCandidates(lookupUn, hostFn), lookupUn)
	if err != nil {
		t.Fatalf("ResolveNodeStorageLimits(unmatched): %v", err)
	}
	if gotUn.HasVolumeMax || gotUn.HasMinFreeSpace || gotUn.HasMaxStorage {
		t.Fatalf("unmatched node should not produce overrides: %+v", gotUn)
	}
}

func TestResolveNodeStorageLimits_InvalidInputsFailClosed(t *testing.T) {
	candidates := []string{"van"}
	badEnvs := []map[string]string{
		{EnvNodeVolumeMax: "van-no-equals"},
		{EnvNodeVolumeMax: "van=-5"},
		{EnvNodeVolumeMax: "van=abc"},
		{EnvNodeMinFreeSpace: "van=999%"},
		{EnvNodeMinFreeSpace: "van=invalid"},
		{EnvNodeMaxStorage: "van=0"},
		{EnvNodeMaxStorage: "van=notabytesize"},
	}
	for _, env := range badEnvs {
		if _, err := ResolveNodeStorageLimits(candidates, func(k string) string { return env[k] }); err == nil {
			t.Fatalf("expected error for invalid env %+v, got nil", env)
		}
	}
}

func TestStoragePolicy_PerNodeTightMinFreeSpaceEnforcesReadOnly(t *testing.T) {
	policy := DefaultStoragePolicy()
	now := time.Unix(1_700_000_000, 0)
	const total uint64 = 914 << 30 // van's 914 GiB root disk

	// 1. Byte reserve (van=120GiB): warns at <120GiB free, emergency read-only at <60GiB free.
	minBytes, err := ParseMinFreeSpace("120GiB")
	if err != nil {
		t.Fatalf("ParseMinFreeSpace(120GiB): %v", err)
	}
	aWarn := policy.Evaluate(100<<30, total, 10.9, *minBytes, TierNormal, nil, now)
	if !aWarn.RestrictNewAlloc || aWarn.ForceReadOnly {
		t.Fatalf("at 100GiB free (<120GiB): want RestrictNewAlloc=true ForceReadOnly=false, got %+v", aWarn)
	}
	aRO := policy.Evaluate(50<<30, total, 5.4, *minBytes, aWarn.Tier, nil, now.Add(time.Minute))
	if !aRO.RestrictNewAlloc || !aRO.ForceReadOnly || aRO.Tier != TierEmergency {
		t.Fatalf("at 50GiB free (<60GiB emergency reserve): want TierEmergency ForceReadOnly=true, got %+v", aRO)
	}

	// 2. Percent reserve (van=15%): warns at 85% used (15% free), emergency read-only at 92.5% used (7.5% free).
	minPct, err := ParseMinFreeSpace("15%")
	if err != nil {
		t.Fatalf("ParseMinFreeSpace(15%%): %v", err)
	}
	aPctWarn := policy.Evaluate(total*12/100, total, 12.0, *minPct, TierNormal, nil, now)
	if !aPctWarn.RestrictNewAlloc || aPctWarn.ForceReadOnly {
		t.Fatalf("at 12%% free (<15%%): want RestrictNewAlloc=true ForceReadOnly=false, got %+v", aPctWarn)
	}
	aPctRO := policy.Evaluate(total*7/100, total, 7.0, *minPct, aPctWarn.Tier, nil, now.Add(time.Minute))
	if !aPctRO.RestrictNewAlloc || !aPctRO.ForceReadOnly || aPctRO.Tier != TierEmergency {
		t.Fatalf("at 7%% free (<7.5%% emergency): want TierEmergency ForceReadOnly=true, got %+v", aPctRO)
	}
}

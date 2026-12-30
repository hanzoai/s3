package command

import (
	"testing"

	"hanzo.ai/s3/s3/util"
)

func TestResolveVolumeStorageLimits_PrecedenceAndFallback(t *testing.T) {
	// 1. Per-node overrides take precedence over global flags.
	env := map[string]string{
		"NODE_NAME":              "van",
		"POD_NAME":               "s3-2",
		util.EnvNodeVolumeMax:    "van=14,evo=40,dgx=90",
		util.EnvNodeMinFreeSpace: "van=120GiB,evo=100GiB,dgx=150GiB",
		util.EnvNodeMaxStorage:   "van=400GiB,evo=900GiB,dgx=2000GiB",
	}
	effMax, minSpaces, maxStorage, err := resolveVolumeStorageLimits(
		"4000", "", "5",
		func(k string) string { return env[k] },
		func() (string, error) { return "van", nil },
	)
	if err != nil {
		t.Fatalf("resolveVolumeStorageLimits(van): %v", err)
	}
	if effMax != "14" {
		t.Fatalf("effectiveMax = %q, want 14", effMax)
	}
	if len(minSpaces) != 1 || minSpaces[0].Type != util.AsBytes || minSpaces[0].Bytes != (120<<30) {
		t.Fatalf("minFreeSpaces = %+v, want [120GiB]", minSpaces)
	}
	if maxStorage != (400 << 30) {
		t.Fatalf("maxStorageBytes = %d, want %d", maxStorage, uint64(400<<30))
	}

	// 2. Pod-name match with percentage minFreeSpace overrides global -volume.minFreeSpace.
	envPct := map[string]string{
		"POD_NAME":               "s3-2",
		util.EnvNodeMinFreeSpace: "s3-2=15%,evo=10%",
	}
	effMax2, minSpaces2, maxStorage2, err := resolveVolumeStorageLimits(
		"4000", "20GiB", "5",
		func(k string) string { return envPct[k] },
		func() (string, error) { return "other", nil },
	)
	if err != nil {
		t.Fatalf("resolveVolumeStorageLimits(pod s3-2): %v", err)
	}
	if effMax2 != "4000" {
		t.Fatalf("effectiveMax = %q, want global 4000", effMax2)
	}
	if len(minSpaces2) != 1 || minSpaces2[0].Type != util.AsPercent || minSpaces2[0].Percent != 15 {
		t.Fatalf("minFreeSpaces = %+v, want [15%%]", minSpaces2)
	}
	if maxStorage2 != 0 {
		t.Fatalf("maxStorageBytes = %d, want 0", maxStorage2)
	}

	// 3. Unmatched node falls back cleanly to global defaults.
	envMiss := map[string]string{
		"NODE_NAME":              "new-node",
		util.EnvNodeVolumeMax:    "van=14",
		util.EnvNodeMinFreeSpace: "van=120GiB",
		util.EnvNodeMaxStorage:   "van=400GiB",
	}
	effMax3, minSpaces3, maxStorage3, err := resolveVolumeStorageLimits(
		"4000", "", "5",
		func(k string) string { return envMiss[k] },
		func() (string, error) { return "new-node", nil },
	)
	if err != nil {
		t.Fatalf("resolveVolumeStorageLimits(fallback): %v", err)
	}
	if effMax3 != "4000" {
		t.Fatalf("fallback effectiveMax = %q, want 4000", effMax3)
	}
	if len(minSpaces3) != 1 || minSpaces3[0].Type != util.AsPercent || minSpaces3[0].Percent != 5 {
		t.Fatalf("fallback minFreeSpaces = %+v, want [5%%]", minSpaces3)
	}
	if maxStorage3 != 0 {
		t.Fatalf("fallback maxStorageBytes = %d, want 0", maxStorage3)
	}
}

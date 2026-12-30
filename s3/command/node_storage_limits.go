package command

import (
	"os"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/util"
)

// resolveVolumeStorageLimits merges global CLI flags (-volume.max,
// -volume.minFreeSpace, -volume.minFreeSpacePercent) with per-node environment
// overrides (S3_NODE_VOLUME_MAX, S3_NODE_MIN_FREE_SPACE, S3_NODE_MAX_STORAGE)
// matched by NODE_NAME -> POD_NAME -> os.Hostname().
func resolveVolumeStorageLimits(
	maxVolumeCounts, minFreeSpaceFlag, minFreeSpacePercentFlag string,
	envLookup func(string) string,
	hostnameFn func() (string, error),
) (effectiveMax string, minFreeSpaces []util.MinFreeSpace, maxStorageBytes uint64, err error) {
	if envLookup == nil {
		envLookup = os.Getenv
	}
	if hostnameFn == nil {
		hostnameFn = os.Hostname
	}

	effectiveMax = maxVolumeCounts
	effectiveMinFree := minFreeSpaceFlag

	candidates := util.NodeIdentityCandidates(envLookup, hostnameFn)
	limits, err := util.ResolveNodeStorageLimits(candidates, envLookup)
	if err != nil {
		return "", nil, 0, err
	}
	if limits.HasVolumeMax {
		glog.V(0).Infof("per-node storage limit: %s matched %q -> volume.max=%s (overriding %s)",
			util.EnvNodeVolumeMax, limits.VolumeMaxKey, limits.VolumeMax, maxVolumeCounts)
		effectiveMax = limits.VolumeMax
	}
	if limits.HasMinFreeSpace {
		glog.V(0).Infof("per-node storage limit: %s matched %q -> minFreeSpace=%s (overriding flag=%q percent=%q)",
			util.EnvNodeMinFreeSpace, limits.MinFreeSpaceKey, limits.MinFreeSpace, minFreeSpaceFlag, minFreeSpacePercentFlag)
		effectiveMinFree = limits.MinFreeSpace
	}
	if limits.HasMaxStorage {
		glog.V(0).Infof("per-node storage limit: %s matched %q -> maxStorage=%s (%d bytes)",
			util.EnvNodeMaxStorage, limits.MaxStorageKey, util.BytesToHumanReadable(limits.MaxStorageBytes), limits.MaxStorageBytes)
		maxStorageBytes = limits.MaxStorageBytes
	}

	minFreeSpaces = util.MustParseMinFreeSpace(effectiveMinFree, minFreeSpacePercentFlag)
	return effectiveMax, minFreeSpaces, maxStorageBytes, nil
}

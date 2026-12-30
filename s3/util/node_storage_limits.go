package util

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	// EnvNodeVolumeMax maps node or pod names to -volume.max overrides, e.g.:
	//   S3_NODE_VOLUME_MAX=van=14,evo=40,dgx=90
	// Multi-directory values can be semicolon-separated (e.g. van=14;14).
	EnvNodeVolumeMax = "S3_NODE_VOLUME_MAX"

	// EnvNodeMinFreeSpace maps node or pod names to -volume.minFreeSpace
	// overrides (bytes or percentage), e.g.:
	//   S3_NODE_MIN_FREE_SPACE=van=120GiB,evo=100GiB,dgx=150GiB
	//   S3_NODE_MIN_FREE_SPACE=van=15%,evo=10%,dgx=5%
	EnvNodeMinFreeSpace = "S3_NODE_MIN_FREE_SPACE"

	// EnvNodeMaxStorage maps node or pod names to a per-node local volume
	// storage byte ceiling, e.g.:
	//   S3_NODE_MAX_STORAGE=van=400GiB,evo=900GiB,dgx=2000GiB
	// Reaching 90% restricts new volume allocations; reaching 100% marks local
	// volumes read-only so the master routes new writes to nodes with headroom.
	EnvNodeMaxStorage = "S3_NODE_MAX_STORAGE"
)

// NodeStorageLimits holds resolved per-node storage limit overrides.
type NodeStorageLimits struct {
	VolumeMaxKey    string
	VolumeMax       string
	HasVolumeMax    bool
	MinFreeSpaceKey string
	MinFreeSpace    string
	HasMinFreeSpace bool
	MaxStorageKey   string
	MaxStorageBytes uint64
	HasMaxStorage   bool
}

// NodeIdentityCandidates returns ordered, deduplicated lowercase identity
// candidates for matching per-node limit overrides: NODE_NAME -> POD_NAME ->
// os.Hostname() (including short hostname before the first '.' for FQDNs).
func NodeIdentityCandidates(envLookup func(string) string, hostnameFn func() (string, error)) []string {
	if envLookup == nil {
		envLookup = os.Getenv
	}
	if hostnameFn == nil {
		hostnameFn = os.Hostname
	}

	seen := make(map[string]struct{}, 6)
	var out []string
	add := func(raw string) {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			return
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
		if dot := strings.IndexByte(v, '.'); dot > 0 {
			short := v[:dot]
			if _, ok := seen[short]; !ok {
				seen[short] = struct{}{}
				out = append(out, short)
			}
		}
	}

	add(envLookup("NODE_NAME"))
	add(envLookup("POD_NAME"))
	if h, err := hostnameFn(); err == nil {
		add(h)
	}
	return out
}

// ParseNodeLimitMap parses a comma-separated list of key=value overrides
// (e.g. "van=120GiB,evo=100GiB,dgx=150GiB") into a lowercase-keyed map.
func ParseNodeLimitMap(raw string) (map[string]string, error) {
	result := make(map[string]string)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return result, nil
	}
	for _, entry := range strings.Split(trimmed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("invalid node limit entry %q: expected key=value", entry)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			return nil, fmt.Errorf("invalid node limit entry %q: empty key or value", entry)
		}
		result[k] = v
	}
	return result, nil
}

func matchNodeLimit(m map[string]string, candidates []string) (key, val string, ok bool) {
	for _, c := range candidates {
		if v, found := m[c]; found {
			return c, v, true
		}
	}
	return "", "", false
}

// ResolveNodeStorageLimits resolves S3_NODE_VOLUME_MAX, S3_NODE_MIN_FREE_SPACE,
// and S3_NODE_MAX_STORAGE against the ordered identity candidates.
func ResolveNodeStorageLimits(candidates []string, envLookup func(string) string) (NodeStorageLimits, error) {
	if envLookup == nil {
		envLookup = os.Getenv
	}
	var out NodeStorageLimits

	if raw := envLookup(EnvNodeVolumeMax); strings.TrimSpace(raw) != "" {
		m, err := ParseNodeLimitMap(raw)
		if err != nil {
			return NodeStorageLimits{}, fmt.Errorf("%s: %w", EnvNodeVolumeMax, err)
		}
		if key, val, ok := matchNodeLimit(m, candidates); ok {
			parts := strings.Split(val, ";")
			normalized := make([]string, 0, len(parts))
			for _, p := range parts {
				p = strings.TrimSpace(p)
				n, err := strconv.ParseInt(p, 10, 32)
				if err != nil || n < 0 {
					return NodeStorageLimits{}, fmt.Errorf("%s[%s]: invalid volume max %q", EnvNodeVolumeMax, key, p)
				}
				normalized = append(normalized, strconv.FormatInt(n, 10))
			}
			out.VolumeMaxKey = key
			out.VolumeMax = strings.Join(normalized, ",")
			out.HasVolumeMax = true
		}
	}

	if raw := envLookup(EnvNodeMinFreeSpace); strings.TrimSpace(raw) != "" {
		m, err := ParseNodeLimitMap(raw)
		if err != nil {
			return NodeStorageLimits{}, fmt.Errorf("%s: %w", EnvNodeMinFreeSpace, err)
		}
		if key, val, ok := matchNodeLimit(m, candidates); ok {
			parts := strings.Split(val, ";")
			normalized := make([]string, 0, len(parts))
			for _, p := range parts {
				p = strings.TrimSpace(p)
				if _, err := ParseMinFreeSpace(p); err != nil {
					return NodeStorageLimits{}, fmt.Errorf("%s[%s]: invalid minFreeSpace %q: %w", EnvNodeMinFreeSpace, key, p, err)
				}
				normalized = append(normalized, p)
			}
			out.MinFreeSpaceKey = key
			out.MinFreeSpace = strings.Join(normalized, ",")
			out.HasMinFreeSpace = true
		}
	}

	if raw := envLookup(EnvNodeMaxStorage); strings.TrimSpace(raw) != "" {
		m, err := ParseNodeLimitMap(raw)
		if err != nil {
			return NodeStorageLimits{}, fmt.Errorf("%s: %w", EnvNodeMaxStorage, err)
		}
		if key, val, ok := matchNodeLimit(m, candidates); ok {
			bytes, err := ParseBytes(val)
			if err != nil || bytes == 0 {
				return NodeStorageLimits{}, fmt.Errorf("%s[%s]: invalid maxStorage %q", EnvNodeMaxStorage, key, val)
			}
			out.MaxStorageKey = key
			out.MaxStorageBytes = bytes
			out.HasMaxStorage = true
		}
	}

	return out, nil
}

// ResolveNodeStorageLimitsFromEnv resolves per-node storage limit overrides
// using the process environment and os.Hostname().
func ResolveNodeStorageLimitsFromEnv() (NodeStorageLimits, error) {
	return ResolveNodeStorageLimits(NodeIdentityCandidates(os.Getenv, os.Hostname), os.Getenv)
}

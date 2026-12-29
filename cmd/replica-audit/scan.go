//go:build linux

package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"google.golang.org/protobuf/encoding/protojson"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
	"hanzo.ai/s3/s3/storage/idx"
	"hanzo.ai/s3/s3/storage/needle"
	"hanzo.ai/s3/s3/storage/types"
)

const (
	maxRows     = 1 << 20
	maxVolumes  = 8192
	maxMetadata = 64 << 10
)

type volume struct {
	ID          uint32
	Status      string
	Reason      string `json:",omitempty"`
	Live, Bytes uint64
	Digest      string
}
type report struct {
	Version int
	Node    int
	Volumes []volume
}

// Directory entries are never serialized. Compare inode and ctime as well as
// mtime and size so rotation and same-size edits invalidate the observation.
type stamp struct {
	dev, ino          uint64
	size              int64
	modified, changed syscall.Timespec
}

func snapshot(info os.FileInfo) stamp {
	st := info.Sys().(*syscall.Stat_t)
	return stamp{uint64(st.Dev), st.Ino, st.Size, st.Mtim, st.Ctim}
}

type files struct {
	base                      string
	index, meta, data, sorted stamp
	blocked                   string
}

func (f *files) block(code string) {
	// Directory entry order is unspecified. Report a deterministic guard.
	if f.blocked == "" || code < f.blocked {
		f.blocked = code
	}
}

var errScan = errors.New("incomplete or unsupported volume directory")

func inventory(root *os.Root, only []uint32) (map[uint32]files, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, errScan
	}
	defer dir.Close()
	before, err := dir.Stat()
	if err != nil {
		return nil, errScan
	}
	result := map[uint32]files{}
	foundVolume := false
	for {
		entries, e := dir.ReadDir(256)
		if e != nil && e != io.EOF {
			return nil, errScan
		}
		for _, entry := range entries {
			name := entry.Name()
			ext := filepath.Ext(name)
			switch ext {
			case ".idx", ".dat", ".vif", ".cpc", ".cpd", ".cpx", ".cpldb", ".sdx":
			default:
				if !strings.HasPrefix(ext, ".ec") {
					continue
				}
			}
			base := strings.TrimSuffix(name, ext)
			part := base[strings.LastIndexByte(base, '_')+1:]
			n, err := strconv.ParseUint(part, 10, 32)
			if err != nil || n == 0 || strconv.FormatUint(n, 10) != part {
				return nil, errScan
			}
			id := uint32(n)
			foundVolume = true
			if only != nil {
				if _, selected := slices.BinarySearch(only, id); !selected {
					continue
				}
			}
			f := result[id]
			if f.base != "" && f.base != base {
				return nil, errScan
			}
			f.base = base
			info, err := root.Lstat(name)
			if err != nil {
				return nil, errScan
			}
			switch ext {
			case ".idx":
				f.index = snapshot(info)
			case ".dat":
				f.data = snapshot(info)
			case ".vif":
				f.meta = snapshot(info)
			case ".sdx":
				f.sorted = snapshot(info)
			case ".cpc", ".cpd", ".cpx", ".cpldb":
				f.block("compaction")
			default:
				f.block("erasure_coded")
			}
			if !info.Mode().IsRegular() {
				f.block("nonregular")
			} else if info.Sys().(*syscall.Stat_t).Nlink != 1 {
				f.block("multiple_links")
			}
			result[id] = f
			if len(result) > maxVolumes {
				return nil, errScan
			}
		}
		if e == io.EOF {
			break
		}
	}
	after, err := dir.Stat()
	if err != nil || snapshot(before) != snapshot(after) || !foundVolume {
		return nil, errScan
	}
	return result, nil
}

func openStable(root *os.Root, name string, want stamp) (*os.File, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errScan
	}
	if !unchanged(f, want) {
		f.Close()
		return nil, errScan
	}
	return f, nil
}
func unchanged(f *os.File, want stamp) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode().IsRegular() && snapshot(fi) == want
}

type row struct {
	id     types.NeedleId
	offset types.Offset
	size   types.Size
}

// Replay the same delete predicate as storage.doLoading. The latest record
// for each ID wins. Offset and log order never enter the canonical digest.
func fold(file io.ReaderAt, f files, buf *[]row, v *volume) string {
	rows := (*buf)[:0]
	var data [12]byte
	count := int(f.index.size / types.NeedleMapEntrySize)
	if count > cap(rows) {
		return "row_limit"
	}
	r := io.NewSectionReader(file, 0, f.index.size)
	var reason string
	err := idx.WalkIndexFile(r, 0, func(id types.NeedleId, off types.Offset, size types.Size) error {
		if off.IsZero() || size.IsDeleted() {
			size = types.TombstoneFileSize
		} else if off.ToActualOffset() >= f.data.size {
			reason = "offset_past_end"
			return errScan
		} else if needle.GetActualSize(size, needle.Version3) > f.data.size-off.ToActualOffset() {
			reason = "truncated_tail"
			return errScan
		}
		rows = append(rows, row{id, off, size})
		return nil
	})
	if reason != "" {
		return reason
	}
	if err != nil {
		return "index_read"
	}
	if len(rows) != count {
		return "index_short_read"
	}
	// Stable sort preserves write order among repeated IDs and leaves
	// space in each 16-byte row for the local offset. Compact into the
	// same buffer so a sorted sidecar needs no second resident table.
	slices.SortStableFunc(rows, func(a, b row) int { return cmp.Compare(a.id, b.id) })
	h := sha256.New()
	// Bind the local namespace to the evidence without exposing its name.
	h.Write([]byte("s3-live-v1\x00" + f.base + "\x00"))
	*buf = rows[:0]
	for i, x := range rows {
		if i+1 < len(rows) && x.id == rows[i+1].id {
			continue
		}
		// Keep explicit latest deletions for the private pair classifier.
		// They never enter a live digest or a sorted lookup comparison.
		*buf = append(*buf, x)
		if x.size.IsDeleted() {
			continue
		}
		binary.BigEndian.PutUint64(data[:8], uint64(x.id))
		binary.BigEndian.PutUint32(data[8:], uint32(x.size))
		h.Write(data[:])
		v.Live++
		v.Bytes += uint64(x.size)
	}
	v.Digest = hex.EncodeToString(h.Sum(nil))
	return ""
}

// SortedFileNeedleMap.Get binary-searches this table. A strictly newer
// table can be reused on open; older or equal would normally be rebuilt.
// Neither timestamp proves which table is active, so require both live
// views to agree, including offsets within this replica's own data file.
func checkSorted(file io.ReaderAt, f files, live []row) string {
	if f.sorted.size%types.NeedleMapEntrySize != 0 {
		return "partial_sorted_row"
	}
	count := f.sorted.size / types.NeedleMapEntrySize
	if count > maxRows {
		return "sorted_limit"
	}
	mismatch := "sorted_stale_mismatch"
	if f.sorted.modified.Nano() > f.index.modified.Nano() {
		mismatch = "sorted_newer_mismatch"
	}
	var prev types.NeedleId
	var seen int64
	var n int
	skipDeleted := func() {
		for n < len(live) && live[n].size.IsDeleted() {
			n++
		}
	}
	var reason string
	err := idx.WalkIndexFile(io.NewSectionReader(file, 0, f.sorted.size), 0, func(id types.NeedleId, off types.Offset, size types.Size) error {
		if seen > 0 && id <= prev {
			reason = "sorted_order"
			return errScan
		}
		prev = id
		seen++
		// The encoder emits only live rows. Delete patches the size
		// in place to -1, preserving the existing key and offset.
		if off.IsZero() || (size.IsDeleted() && !size.IsTombstone()) {
			reason = "sorted_encoding"
			return errScan
		}
		if size.IsTombstone() {
			return nil
		}
		skipDeleted()
		if n >= len(live) || live[n] != (row{id, off, size}) {
			reason = mismatch
			return errScan
		}
		n++
		return nil
	})
	skipDeleted()
	switch {
	case reason != "":
		return reason
	case err != nil || seen != count:
		return "sorted_read"
	case n != len(live):
		return mismatch
	default:
		return ""
	}
}

func readVolume(root *os.Root, id uint32, f files, buf *[]row) volume {
	invalid := func(reason string) volume { return volume{ID: id, Status: "unsupported", Reason: reason} }
	unstable := volume{ID: id, Status: "unstable"}
	switch {
	case f.blocked != "":
		return invalid(f.blocked)
	case f.index == (stamp{}):
		return invalid("missing_index")
	case f.data == (stamp{}):
		return invalid("missing_data")
	case f.data.size < 8:
		return invalid("short_data_header")
	case f.meta == (stamp{}):
		return invalid("missing_metadata")
	case f.meta.size <= 0:
		return invalid("empty_metadata")
	case f.meta.size > maxMetadata:
		return invalid("metadata_limit")
	case types.OffsetSize != 4:
		return invalid("build_offset_width")
	case f.index.size%types.NeedleMapEntrySize != 0:
		return invalid("partial_index_row")
	case f.index.size/types.NeedleMapEntrySize > maxRows:
		return invalid("row_limit")
	}
	vf, err := openStable(root, f.base+".vif", f.meta)
	if err != nil {
		return unstable
	}
	defer vf.Close()
	b, err := io.ReadAll(io.LimitReader(vf, maxMetadata+1))
	if err != nil || int64(len(b)) != f.meta.size {
		return unstable
	}
	var meta volume_server_pb.VolumeInfo
	switch {
	case protojson.Unmarshal(b, &meta) != nil:
		return invalid("metadata_decode")
	case meta.Version != 3:
		return invalid("volume_version")
	case meta.BytesOffset != 4:
		return invalid("offset_width")
	case meta.Replication != "" && meta.Replication != "010":
		return invalid("replication")
	case len(meta.Files) != 0:
		return invalid("remote")
	case meta.EcShardConfig != nil:
		return invalid("ec_config")
	}
	ix, err := openStable(root, f.base+".idx", f.index)
	if err != nil {
		return unstable
	}
	defer ix.Close()
	v := volume{ID: id, Status: "stable"}
	reason := fold(ix, f, buf, &v)
	if reason == "" && f.sorted != (stamp{}) {
		table, err := openStable(root, f.base+".sdx", f.sorted)
		if err != nil {
			return unstable
		}
		defer table.Close()
		reason = checkSorted(table, f, *buf)
		if !unchanged(table, f.sorted) {
			return unstable
		}
	}
	if !unchanged(ix, f.index) || !unchanged(vf, f.meta) {
		return unstable
	}
	if reason != "" {
		return invalid(reason)
	}
	return v
}

func scan(path string, node int) (report, error) {
	return scanWith(path, node, nil, nil)
}

func scanWith(path string, node int, only []uint32, visit func(volume, string, []row) error) (report, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return report{}, errScan
	}
	defer root.Close()
	current, err := os.Lstat(path)
	if err != nil || !current.IsDir() {
		return report{}, errScan
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(opened, current) {
		return report{}, errScan
	}
	first, err := inventory(root, only)
	if err != nil {
		return report{}, err
	}
	r := report{Version: 1, Node: node}
	var capacity int
	for id, f := range first {
		r.Volumes = append(r.Volumes, volume{ID: id})
		capacity = max(capacity, int(min(maxRows, f.index.size/types.NeedleMapEntrySize)))
	}
	slices.SortFunc(r.Volumes, func(a, b volume) int { return cmp.Compare(a.ID, b.ID) })
	buf := make([]row, capacity)
	for i, v := range r.Volumes {
		f := first[v.ID]
		r.Volumes[i] = readVolume(root, v.ID, f, &buf)
		if visit != nil {
			if err := visit(r.Volumes[i], f.base, buf); err != nil {
				return report{}, err
			}
		}
	}
	return finish(root, path, opened, first, r, only)
}

func finish(root *os.Root, path string, opened os.FileInfo, first map[uint32]files, r report, only []uint32) (report, error) {
	// Check the scoped inventory again, including the data file metadata. Never
	// open a .dat file. A newly discovered volume invalidates the topology.
	last, err := inventory(root, only)
	if err != nil || len(last) != len(first) {
		return report{}, errScan
	}
	for i, v := range r.Volumes {
		f, ok := last[v.ID]
		if !ok {
			return report{}, errScan
		}
		if f != first[v.ID] {
			r.Volumes[i] = volume{ID: v.ID, Status: "unstable"}
		}
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(opened, current) {
		return report{}, errScan
	}
	return r, nil
}

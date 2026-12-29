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
	base              string
	index, meta, data stamp
	blocked           bool
}

var errScan = errors.New("incomplete or unsupported volume directory")

func inventory(root *os.Root) (map[uint32]files, error) {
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
			f := result[id]
			if f.base != "" && f.base != base {
				return nil, errScan
			}
			f.base = base
			info, err := root.Lstat(name)
			if err != nil {
				return nil, errScan
			}
			if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
				f.blocked = true
			}
			switch ext {
			case ".idx":
				f.index = snapshot(info)
			case ".dat":
				f.data = snapshot(info)
			case ".vif":
				f.meta = snapshot(info)
			default:
				f.blocked = true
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
	if err != nil || snapshot(before) != snapshot(after) || len(result) == 0 {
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
	id   types.NeedleId
	seq  uint32
	size types.Size
}

// Replay the same delete predicate as storage.doLoading. The latest record
// for each ID wins. Offset and log order never enter the canonical digest.
func fold(file io.ReaderAt, f files, buf []row, v *volume) bool {
	rows := buf[:0]
	var data [12]byte
	count := int(f.index.size / types.NeedleMapEntrySize)
	if count > cap(rows) {
		return false
	}
	r := io.NewSectionReader(file, 0, f.index.size)
	err := idx.WalkIndexFile(r, 0, func(id types.NeedleId, off types.Offset, size types.Size) error {
		if off.IsZero() || size.IsDeleted() {
			size = types.TombstoneFileSize
		} else if off.ToActualOffset()+needle.GetActualSize(size, needle.Version3) > f.data.size {
			return errScan
		}
		rows = append(rows, row{id, uint32(len(rows)), size})
		return nil
	})
	if err != nil || len(rows) != count {
		return false
	}
	slices.SortFunc(rows, func(a, b row) int {
		if c := cmp.Compare(a.id, b.id); c != 0 {
			return c
		}
		return cmp.Compare(a.seq, b.seq)
	})
	h := sha256.New()
	// Bind the local namespace to the evidence without exposing its name.
	h.Write([]byte("s3-live-v1\x00" + f.base + "\x00"))
	for i, x := range rows {
		if x.size.IsDeleted() || (i+1 < len(rows) && x.id == rows[i+1].id) {
			continue
		}
		binary.BigEndian.PutUint64(data[:8], uint64(x.id))
		binary.BigEndian.PutUint32(data[8:], uint32(x.size))
		h.Write(data[:])
		v.Live++
		v.Bytes += uint64(x.size)
	}
	v.Digest = hex.EncodeToString(h.Sum(nil))
	return true
}

func readVolume(root *os.Root, id uint32, f files, buf []row) volume {
	invalid := volume{ID: id, Status: "unsupported"}
	unstable := volume{ID: id, Status: "unstable"}
	if f.blocked || f.index == (stamp{}) || f.data.size < 8 || f.meta.size <= 0 || f.meta.size > maxMetadata || f.index.size%types.NeedleMapEntrySize != 0 || f.index.size/types.NeedleMapEntrySize > maxRows {
		return invalid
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
	if protojson.Unmarshal(b, &meta) != nil || meta.Version != 3 || meta.BytesOffset != 4 || types.OffsetSize != 4 ||
		(meta.Replication != "" && meta.Replication != "010") || len(meta.Files) != 0 || meta.EcShardConfig != nil {
		return invalid
	}
	ix, err := openStable(root, f.base+".idx", f.index)
	if err != nil {
		return unstable
	}
	defer ix.Close()
	v := volume{ID: id, Status: "stable"}
	ok := fold(ix, f, buf, &v)
	if !unchanged(ix, f.index) || !unchanged(vf, f.meta) {
		return unstable
	}
	if !ok {
		return invalid
	}
	return v
}

func scan(path string, node int) (report, error) {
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
	first, err := inventory(root)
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
		r.Volumes[i] = readVolume(root, v.ID, first[v.ID], buf)
	}
	return finish(root, path, opened, first, r)
}

func finish(root *os.Root, path string, opened os.FileInfo, first map[uint32]files, r report) (report, error) {
	// Check the whole inventory again, including the data file metadata. Never
	// open a .dat file. A newly discovered volume invalidates the topology.
	last, err := inventory(root)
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

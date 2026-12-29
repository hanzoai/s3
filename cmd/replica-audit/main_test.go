//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const vif = `{"files":[],"version":3,"bytesOffset":4,"ecShardConfig":null}`
const secret = "synthetic_namespace_"
const key = 9384398291

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func put(t *testing.T, p string, b []byte) { t.Helper(); check(t, os.WriteFile(p, b, 0600)) }

type rec struct {
	id     uint64
	offset uint32
	size   int32
}

func fixture(t *testing.T, dir string, id int, rr ...rec) string {
	t.Helper()
	base := filepath.Join(dir, secret+strconv.Itoa(id))
	var b bytes.Buffer
	check(t, binary.Write(&b, binary.BigEndian, rr))
	put(t, base+".idx", b.Bytes())
	put(t, base+".vif", []byte(vif))
	put(t, base+".dat", make([]byte, 8192))
	check(t, os.Chmod(base+".dat", 0000)) // metadata only
	return base
}

func TestReplay(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, 1, rec{key, 1, 100}, rec{2, 20, 15}, rec{3, 50, 2}, rec{2, 50, -1}, rec{key, 89, 9}, rec{4, 130, 0}, rec{3, 0, 2}, rec{5, 32, -5})
	first, err := scan(dir, 1)
	check(t, err)
	a := first.Volumes[0]
	if a.Status != "stable" || a.Live != 2 || a.Bytes != 9 {
		t.Fatalf("wrong summary %+v", a)
	}
	base := fixture(t, t.TempDir(), 1, rec{4, 1, 0}, rec{key, 45, 9})
	put(t, base+".vif", []byte(`{"replication":"010","version":3,"bytesOffset":4}`))
	b, err := scan(filepath.Dir(base), 2)
	check(t, err)
	if b.Volumes[0] != a {
		t.Fatal("offset and compaction order should not matter")
	}
	for _, records := range [][]rec{{{5, 1, 0}, {key, 45, 9}}, {{4, 1, 9}, {key, 45, 0}}} {
		d := t.TempDir()
		fixture(t, d, 1, records...)
		changed, err := scan(d, 2)
		check(t, err)
		if changed.Volumes[0].Digest == a.Digest {
			t.Fatal("missed ID or per-key size change with equal totals")
		}
	}
}

func TestRefuse(t *testing.T) {
	for kind, want := range map[string]string{"truncated": "partial_index_row",
		"remote":      "remote",
		"format":      "volume_version",
		"width":       "offset_width",
		"replication": "replication",
		"offset":      "truncated_tail",
		"past":        "offset_past_end",
		"marker":      "compaction",
		"unsupported": "erasure_coded",
		"symlink":     "nonregular",
		"large":       "row_limit",
		"missing":     "missing_index",
		"decode":      "metadata_decode",
		"empty":       "empty_metadata",
		"short":       "short_data_header",
		"missingdata": "missing_data",
		"missingmeta": "missing_metadata",
		"metadata":    "metadata_limit",
		"linked":      "multiple_links",
		"ec":          "ec_config"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			p := fixture(t, dir, 5, rec{key, 1, 9})
			switch kind {
			case "past":
				check(t, os.Chmod(p+".dat", 0600))
				check(t, os.Truncate(p+".dat", 8))
			case "decode":
				put(t, p+".vif", []byte(secret))
			case "empty":
				put(t, p+".vif", nil)
			case "short":
				check(t, os.Chmod(p+".dat", 0600))
				check(t, os.Truncate(p+".dat", 7))
			case "missingdata":
				check(t, os.Remove(p+".dat"))
			case "missingmeta":
				check(t, os.Remove(p+".vif"))
			case "metadata":
				check(t, os.Truncate(p+".vif", maxMetadata+1))
			case "linked":
				check(t, os.Link(p+".idx", p+".link"))
			case "ec":
				put(t, p+".vif", []byte(`{"version":3,"bytesOffset":4,"ecShardConfig":{}}`))
			case "truncated":
				check(t, os.Truncate(p+".idx", 15))
			case "remote":
				put(t, p+".vif", []byte(`{"version":3,"bytesOffset":4,"files":[{}]}`))
			case "format":
				put(t, p+".vif", []byte(`{"version":2,"bytesOffset":4}`))
			case "width":
				put(t, p+".vif", []byte(`{"version":3,"bytesOffset":5}`))
			case "replication":
				put(t, p+".vif", []byte(`{"version":3,"bytesOffset":4,"replication":"001"}`))
			case "offset":
				check(t, os.Chmod(p+".dat", 0600))
				check(t, os.Truncate(p+".dat", 10))
			case "marker":
				put(t, p+".cpc", nil)
			case "unsupported":
				put(t, p+".ecx", nil)
			case "symlink":
				check(t, os.Remove(p+".idx"))
				check(t, os.Symlink(p+".dat", p+".idx"))
			case "large":
				check(t, os.Truncate(p+".idx", (maxRows+1)*16))
			case "missing":
				check(t, os.Remove(p+".idx"))
			}
			r, err := scan(dir, 1)
			check(t, err)
			if !valid(r) || r.Volumes[0].Reason != want {
				t.Fatalf("got %q want %q", r.Volumes[0].Reason, want)
			}
			if r.Volumes[0].Status != "unsupported" || r.Volumes[0].Digest != "" {
				t.Fatal("unsupported snapshot accepted")
			}
		})
	}
}

func TestRotation(t *testing.T) {
	for _, kind := range []string{"replace", "append", "rewrite", "metadata", "new"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			p := fixture(t, dir, 1, rec{key, 1, 9})
			root, err := os.OpenRoot(dir)
			check(t, err)
			defer root.Close()
			info, err := root.Stat(".")
			check(t, err)
			first, err := inventory(root, nil)
			check(t, err)
			buf := make([]row, 1)
			r := report{Version: 1, Node: 1, Volumes: []volume{readVolume(root, 1, first[1], &buf)}}
			if r.Volumes[0].Status != "stable" {
				t.Fatal("invalid fixture")
			}
			switch kind {
			case "replace":
				put(t, p+".new", make([]byte, 16))
				check(t, os.Rename(p+".new", p+".idx"))
			case "append":
				check(t, os.Truncate(p+".idx", 32))
			case "rewrite":
				time.Sleep(2 * time.Millisecond)
				put(t, p+".idx", make([]byte, 16))
			case "metadata":
				put(t, p+".vif", nil)
			case "new":
				fixture(t, dir, 2)
			}
			got, err := finish(root, dir, info, first, r, nil)
			if kind == "new" {
				if err == nil {
					t.Fatal("new volume accepted")
				}
				return
			}
			check(t, err)
			if got.Volumes[0].Status != "unstable" || got.Volumes[0].Digest != "" {
				t.Fatal("unstable snapshot accepted")
			}
		})
	}
}

func TestCompare(t *testing.T) {
	paths := []string{}
	for i := 1; i <= 3; i++ {
		d := t.TempDir()
		for id := 1; id <= 3; id++ {
			if id != i {
				fixture(t, d, id, rec{key, uint32(i), 1})
			}
		}
		var b bytes.Buffer
		if run([]string{"scan", "-node", strconv.Itoa(i), "-dir", d}, &b) != 0 {
			t.Fatal("scan failed")
		}
		for _, s := range []string{secret, "9384398291", ".idx", d} {
			if strings.Contains(b.String(), s) {
				t.Fatal("disclosed input")
			}
		}
		p := filepath.Join(t.TempDir(), "summary")
		put(t, p, b.Bytes())
		paths = append(paths, p)
	}
	var out bytes.Buffer
	call := func(expect string) int {
		out.Reset()
		return run(append([]string{"compare", "-expect", expect}, paths...), &out)
	}
	if call("3") != 0 || call("4") != 1 {
		t.Fatal("wrong coverage decision")
	}
	r, err := readReport(paths[0])
	check(t, err)
	r.Volumes[0].Bytes++
	r.Volumes[0].Live++
	r.Volumes = r.Volumes[:1]
	b, err := json.Marshal(r)
	check(t, err)
	put(t, paths[0], b)
	if call("3") != 1 {
		t.Fatal("missed mismatch")
	}
	var summary result
	check(t, json.Unmarshal(out.Bytes(), &summary))
	if summary.Different != 1 || summary.Topology != 1 || summary.Matched != 1 {
		t.Fatal("wrong summary")
	}
	put(t, paths[0], append(b, b...))
	if call("3") != 2 {
		t.Fatal("concatenated input accepted")
	}
	paths[0] = paths[1]
	if call("3") != 2 {
		t.Fatal("duplicate source accepted")
	}
}

func TestFixedReasons(t *testing.T) {
	stable := volume{ID: 2, Status: "stable", Digest: strings.Repeat("0", 64)}
	a := volume{ID: 1, Status: "unsupported", Reason: "offset_past_end"}
	b := volume{ID: 1, Status: "unsupported", Reason: "truncated_tail"}
	reports := []report{{1, 1, []volume{a, stable}}, {1, 2, []volume{b}}, {1, 3, []volume{stable}}}
	got, ok := compare(reports, 2)
	if ok || got.Unsupported != 1 || got.Matched != 1 || got.Reasons[a.Reason] != 1 || got.Reasons[b.Reason] != 1 || len(got.Issues[0].Reasons) != 2 {
		t.Fatal("bad per-copy aggregation")
	}
	reports[0].Volumes[0].Reason = ""
	if !valid(reports[0]) {
		t.Fatal("legacy report rejected")
	}
	reports[0].Volumes[0].Reason = secret
	if got, ok = compare(reports, 2); ok || got.Total != 0 {
		t.Fatal("untrusted diagnostic accepted")
	}
	stable.Reason = "metadata_limit"
	if validReason(stable) {
		t.Fatal("stable row with diagnostic accepted")
	}
}

func TestExtentAndDeleteSemantics(t *testing.T) {
	const last = uint32(0xffffffff)
	const end = int64(last)*8 + 40 // v3: header 16 + size 9 + CRC 4 + timestamp 8 + padding 3
	var b bytes.Buffer
	records := []rec{{key, 1, 0}, {key, 0, 9}, {1, last, -1}, {2, last, -88}, {3, last, 9}}
	check(t, binary.Write(&b, binary.BigEndian, records))
	f := files{index: stamp{size: int64(b.Len())}, data: stamp{size: end}}
	buf := make([]row, len(records))
	var v volume
	if reason := fold(bytes.NewReader(b.Bytes()), f, &buf, &v); reason != "" || v.Live != 1 || v.Bytes != 9 {
		t.Fatal("incorrect 64-bit extent or delete replay", reason)
	}
	f.data.size--
	if reason := fold(bytes.NewReader(b.Bytes()), f, &buf, &volume{}); reason != "truncated_tail" {
		t.Fatal("missing final padded byte", reason)
	}
	f.data.size = end
	if reason := fold(bytes.NewReader(b.Bytes()[:16]), f, &buf, &volume{}); reason != "index_short_read" {
		t.Fatal("undetected partial read", reason)
	}
}

func TestSortedSidecar(t *testing.T) {
	// Index log has an overwrite, an active zero-size record and a deleted
	// key. A freshly regenerated table may omit the in-place tombstone.
	a, b, c := rec{1, 2, 8}, rec{2, 12, 0}, rec{3, 20, -1}
	for _, tc := range []struct {
		name    string
		records []rec
		delta   int
		want    string
	}{
		{"newer", []rec{a, b, c}, 1, ""},
		{"older-agrees", []rec{a, b}, -1, ""},
		{"equal-time-agrees", []rec{a, b}, 0, ""},
		{"wrong-offset", []rec{{1, 1, 8}, b}, 1, "sorted_newer_mismatch"},
		{"stale-size", []rec{{1, 2, 7}, b}, -1, "sorted_stale_mismatch"},
		{"equal-time-missing", []rec{a}, 0, "sorted_stale_mismatch"},
		{"extra", []rec{a, b, {3, 20, 4}}, 1, "sorted_newer_mismatch"},
		{"duplicate", []rec{a, a, b}, 1, "sorted_order"},
		{"unordered", []rec{a, b, c, {2, 1, -1}}, 1, "sorted_order"},
		{"zero-offset", []rec{a, b, {3, 0, -1}}, 1, "sorted_encoding"},
		{"bad-negative", []rec{a, b, {3, 20, -6}}, 1, "sorted_encoding"},
		{"partial", nil, 1, "partial_sorted_row"},
		{"over-cap", nil, 1, "sorted_limit"},
		{"empty", nil, 1, "sorted_newer_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := fixture(t, dir, 1, rec{1, 1, 7}, b, rec{3, 20, 4}, a, rec{3, 0, -1})
			base, err := scan(dir, 1)
			check(t, err)
			var encoded bytes.Buffer
			check(t, binary.Write(&encoded, binary.BigEndian, tc.records))
			put(t, p+".sdx", encoded.Bytes())
			switch tc.name {
			case "partial":
				check(t, os.Truncate(p+".sdx", 1))
			case "over-cap":
				check(t, os.Truncate(p+".sdx", (maxRows+1)*16))
			}
			when := time.Unix(100000, 0)
			check(t, os.Chtimes(p+".idx", when, when))
			check(t, os.Chtimes(p+".sdx", when, when.Add(time.Duration(tc.delta)*time.Second)))
			r, err := scan(dir, 1)
			check(t, err)
			got := r.Volumes[0]
			if !valid(r) || got.Reason != tc.want {
				t.Fatalf("got %q want %q", got.Reason, tc.want)
			}
			if tc.want == "" {
				if got != base.Volumes[0] || got.Live != 2 || got.Bytes != 8 {
					t.Fatal("different local representations should agree")
				}
			} else if got.Status != "unsupported" || got.Digest != "" {
				t.Fatal("ambiguous sorted sidecar accepted")
			}
		})
	}
}

func TestSortedRotationAndEmpty(t *testing.T) {
	dir := t.TempDir()
	p := fixture(t, dir, 1, rec{1, 1, 3}, rec{1, 0, -1})
	put(t, p+".sdx", nil)
	root, err := os.OpenRoot(dir)
	check(t, err)
	defer root.Close()
	info, err := root.Stat(".")
	check(t, err)
	first, err := inventory(root, nil)
	check(t, err)
	r, err := scan(dir, 1)
	check(t, err)
	if r.Volumes[0].Status != "stable" || r.Volumes[0].Live != 0 {
		t.Fatal("empty table after deletions rejected")
	}
	put(t, p+".new", nil)
	check(t, os.Rename(p+".new", p+".sdx"))
	got, err := finish(root, dir, info, first, r, nil)
	check(t, err)
	if got.Volumes[0].Status != "unstable" {
		t.Fatal("missed sidecar rotation")
	}
	check(t, os.Remove(p+".idx"))
	got, err = scan(dir, 1)
	check(t, err)
	if got.Volumes[0].Reason != "missing_index" {
		t.Fatal("solo sidecar accepted")
	}
}

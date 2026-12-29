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
	for _, kind := range []string{"truncated", "remote", "format", "width", "replication", "offset", "marker", "unsupported", "symlink", "large", "missing"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			p := fixture(t, dir, 5, rec{key, 1, 9})
			switch kind {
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
			first, err := inventory(root)
			check(t, err)
			r := report{Version: 1, Node: 1, Volumes: []volume{readVolume(root, 1, first[1], make([]row, 1))}}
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
			got, err := finish(root, dir, info, first, r)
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

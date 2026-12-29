//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fresh(t *testing.T) (s session) {
	t.Helper()
	_, err := rand.Read(s[:])
	check(t, err)
	return s
}

func directories(t *testing.T) [3]string {
	dirs := [3]string{t.TempDir(), t.TempDir(), t.TempDir()}
	// Include a rewrite, a deleted entry resurrected at size zero, and every
	// combination of the three presence states except absent on both.
	fixture(t, dirs[0], 1, rec{key, 2, -1}, rec{key, 3, 0}, rec{2, 5, 19}, rec{2, 6, 10}, rec{3, 8, 1}, rec{4, 10, -1}, rec{5, 11, 3}, rec{7, 13, -1}, rec{8, 15, -6})
	fixture(t, dirs[1], 1, rec{key, 9, 0}, rec{2, 5, 11}, rec{3, 0, 12}, rec{4, 10, 2}, rec{6, 12, 9}, rec{7, 13, -1}, rec{9, 15, -1})
	fixture(t, dirs[0], 2, rec{5, 11, -1})
	fixture(t, dirs[2], 2)
	fixture(t, dirs[1], 3, rec{1, 1, 9})
	fixture(t, dirs[2], 3, rec{1, 2, 9})
	return dirs
}

func streamAll(t *testing.T, key session, dirs [3]string) (all [3][]byte) {
	t.Helper()
	for i, dir := range dirs {
		var b bytes.Buffer
		check(t, key.stream(dir, i+1, contract{total: 3, stale: 0}, &b))
		all[i] = b.Bytes()
	}
	return
}
func readers(all [3][]byte) (in [3]io.Reader) {
	for i, b := range all {
		in[i] = bytes.NewReader(b)
	}
	return
}
func verify(t *testing.T, r classification) {
	t.Helper()
	if r.Total != 3 || r.Matched != 2 || r.Different != 1 || len(r.Volumes) != 3 {
		t.Fatal("incorrect totals")
	}
	a := counts{ID: 1, A: 1, B: 2, EqualLive: 1, ConflictSize: 1, LiveDeleted: 1, DeletedLive: 1, LiveAbsent: 1, AbsentLive: 1, BothDeleted: 1, DeletedAbsent: 1, AbsentDeleted: 1}
	if r.Volumes[0] != a || r.Volumes[1] != (counts{ID: 2, A: 1, B: 3, DeletedAbsent: 1}) || r.Volumes[2] != (counts{ID: 3, A: 2, B: 3, EqualLive: 1}) {
		t.Fatal("incorrect classification")
	}
}

func TestStream(t *testing.T) {
	s := fresh(t)
	dirs := directories(t)
	all := streamAll(t, s, dirs)
	got, err := s.classify(readers(all), contract{total: 3, stale: 0})
	check(t, err)
	verify(t, got)
	other := fresh(t)
	diff := streamAll(t, other, dirs)
	for i, b := range all {
		if bytes.Contains(b, s[:]) || bytes.Contains(b, []byte(secret)) || bytes.Equal(b[:32], diff[i][:32]) {
			t.Fatal("unexpected plaintext or repeat session")
		}
	}
	for _, kind := range []string{"header", "body", "trailer", "trailing", "short", "repeated", "reordered", "session", "expected", "partial", "huge"} {
		t.Run(kind, func(t *testing.T) {
			x := all
			x[2] = slices.Clone(x[2])
			n := 3
			switch kind {
			case "header":
				x[2][0] ^= 1
			case "body":
				x[2][len(x[2])-37] ^= 1
			case "trailer":
				x[2][len(x[2])-1] ^= 1
			case "trailing":
				x[2] = append(x[2], 0)
			case "short":
				x[2] = x[2][:len(x[2])-1]
			case "repeated":
				x[2] = x[1]
			case "reordered":
				x[2], x[1] = x[1], x[2]
			case "session":
				x[2] = diff[2]
			case "expected":
				n = 4
			case "partial":
				x[2] = x[2][:44]
			case "huge":
				x[2][36] = 255
			}
			if partial, err := s.classify(readers(x), contract{total: n, stale: 0}); err == nil || len(partial.Volumes) > 0 {
				t.Fatal("accepted invalid input or released partial evidence")
			}
		})
	}
}

func TestStreamCoverage(t *testing.T) {
	s := fresh(t)
	for _, kind := range []string{"count", "extra", "missing", "namespace"} {
		t.Run(kind, func(t *testing.T) {
			dirs := directories(t)
			switch kind {
			case "count":
				for _, dir := range dirs[:2] {
					fixture(t, dir, 4)
				}
			case "extra":
				fixture(t, dirs[2], 1)
			case "missing":
				for _, suffix := range []string{".dat", ".vif", ".idx"} {
					check(t, os.Remove(filepath.Join(dirs[2], secret+"2"+suffix)))
				}
			case "namespace":
				for _, suffix := range []string{".dat", ".vif", ".idx"} {
					check(t, os.Rename(filepath.Join(dirs[2], secret+"2"+suffix), filepath.Join(dirs[2], "other_2"+suffix)))
				}
			}
			if _, err := s.classify(readers(streamAll(t, s, dirs)), contract{total: 3, stale: 0}); !errors.Is(err, errLayout) {
				t.Fatal("bad coverage accepted", err)
			}
		})
	}
}

type callbackWriter struct {
	bytes.Buffer
	change func()
}

func (w *callbackWriter) Write(b []byte) (int, error) {
	if w.Len() >= 32 && w.change != nil {
		w.change()
		w.change = nil
	}
	return w.Buffer.Write(b)
}

func TestNoFinalProofOnChange(t *testing.T) {
	s := fresh(t)
	dir := t.TempDir()
	rows := make([]rec, 4096)
	for i := range rows {
		rows[i] = rec{uint64(i + 1), 1, 1}
	}
	base := fixture(t, dir, 1, rows...)
	w := &callbackWriter{change: func() { check(t, os.Truncate(base+".idx", 0)) }}
	if err := s.stream(dir, 1, contract{total: 3, stale: 0}, w); !errors.Is(err, errScan) || w.change != nil {
		t.Fatal("concurrent change missed")
	}
	put(t, base+".sdx", []byte{1})
	if err := s.stream(dir, 1, contract{total: 3, stale: 0}, io.Discard); !errors.Is(err, errScan) {
		t.Fatal("unsupported input accepted")
	}
}

func TestSession(t *testing.T) {
	s := fresh(t)
	var v session
	for _, b := range [][]byte{s[:31], append(s[:], 0), make([]byte, 32)} {
		if v.read(bytes.NewReader(b)) == nil {
			t.Fatal("invalid session")
		}
	}
	f, err := os.CreateTemp(t.TempDir(), "output")
	check(t, err)
	defer f.Close()
	if private(f) {
		t.Fatal("regular file treated as private pipe")
	}
}

func TestStaleException(t *testing.T) {
	key := fresh(t)
	dirs := directories(t)
	path := filepath.Join(dirs[0], secret+"1.sdx")
	put(t, path, nil)
	past := time.Unix(123, 0)
	check(t, os.Chtimes(path, past, past))
	if err := key.stream(dirs[0], 1, contract{total: 3, stale: 0}, io.Discard); !errors.Is(err, errScan) {
		t.Fatal("missing opt-in")
	}
	for _, n := range []int{1, 2} {
		c := contract{total: 3, stale: n}
		var all [3][]byte
		for i, d := range dirs {
			var b bytes.Buffer
			check(t, key.stream(d, i+1, c, &b))
			all[i] = b.Bytes()
		}
		if _, err := key.classify(readers(all), contract{total: 3, stale: 0}); err == nil {
			t.Fatal("incompatible expectation")
		}
		got, err := key.classify(readers(all), c)
		if n == 2 {
			if !errors.Is(err, errLayout) || got.Total != 0 {
				t.Fatal("wrong ambiguity count accepted")
			}
			continue
		}
		check(t, err)
		if got.Unsupported != 1 || !slices.Equal(got.UnsupportedIDs, []uint32{1}) || got.Matched != 2 || got.Different != 0 || len(got.Volumes) != 2 || got.Volumes[0].ID != 2 {
			t.Fatal("ambiguous pair classified")
		}
	}
	future := time.Now().Add(time.Hour)
	check(t, os.Chtimes(path, future, future))
	if err := key.stream(dirs[0], 1, contract{total: 3, stale: 1}, io.Discard); !errors.Is(err, errScan) {
		t.Fatal("newer disagreement accepted")
	}
}

// Exercise actual native child processes and inherited file descriptors.
func TestPipeHelper(t *testing.T) {
	if len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	os.Exit(privateMode(os.Args[3:]))
}
func TestThreePipes(t *testing.T) {
	t.Run("whole", func(t *testing.T) { exercisePipes(t, false) })
	t.Run("selected", func(t *testing.T) { exercisePipes(t, true) })
}

func exercisePipes(t *testing.T, selected bool) {
	dirs := directories(t)
	// Exceed both a frame buffer and the usual OS pipe capacity. Ensure
	// the reader can advance hosts that hold different subsets of IDs.
	rows := make([]rec, 8192)
	for i := range rows {
		rows[i] = rec{uint64(i + 10), 1, 3}
	}
	fixture(t, dirs[0], 4, rows...)
	fixture(t, dirs[2], 4, rows...)
	key := fresh(t)
	executable, err := os.Executable()
	check(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := func(args ...string) *exec.Cmd {
		if selected {
			args = append(args, "-only", "1,2,3,4")
		}
		c := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestPipeHelper$", "--"}, args...)...)
		c.Env = []string{"GOMAXPROCS=1"}
		c.Stdin = bytes.NewReader(key[:])
		return c
	}
	consumer := cmd("classify", "-expect", "4")
	var producers []*exec.Cmd
	for i, d := range dirs {
		r, w, err := os.Pipe()
		check(t, err)
		defer r.Close()
		producer := cmd("stream", "-dir", d, "-expect", "4", "-node", strconv.Itoa(i+1))
		producer.Stdout = w
		check(t, producer.Start())
		check(t, w.Close())
		producers = append(producers, producer)
		consumer.ExtraFiles = append(consumer.ExtraFiles, r)
	}
	raw, err := consumer.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatal("unexpected comparison exit", err)
	}
	for _, producer := range producers {
		check(t, producer.Wait())
	}
	var got classification
	check(t, json.Unmarshal(raw, &got))
	if got.Partial != selected || (got.Coverage == "selected_only") != selected {
		t.Fatal("incorrect coverage")
	}
	if len(got.Volumes) != 4 || got.Volumes[3] != (counts{ID: 4, A: 1, B: 3, EqualLive: 8192}) {
		t.Fatal("incorrect large pair")
	}
	got.Volumes = got.Volumes[:3]
	got.Total--
	got.Matched--
	verify(t, got)
	if bytes.Contains(raw, key[:]) || bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("9384398291")) {
		t.Fatal("private data in output")
	}
}

func TestSelectionContract(t *testing.T) {
	for _, input := range []string{"", "0", "01", "2,1", "2,2", "-1", "+1", "1, 2", "1,,2", ",1", "2,", "4294967296", "1.0", "1\n2", strings.Repeat("1,", maxVolumes*6)} {
		var c contract
		if c.selectIDs(input) == nil {
			t.Fatal("invalid selector accepted")
		}
	}
	c := contract{total: 2}
	check(t, c.selectIDs("1,4294967295"))
	if !c.valid() || c.selectIDs("2") == nil {
		t.Fatal("invalid repeated selection")
	}
	c.total = 3
	if c.valid() {
		t.Fatal("wrong selection size")
	}
	c.total = 2
	c.stale = 1
	if c.valid() {
		t.Fatal("stale override with selection")
	}
	var b strings.Builder
	for i := 1; i <= maxVolumes; i++ {
		if i != 1 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(i))
	}
	max := contract{total: maxVolumes}
	check(t, max.selectIDs(b.String()))
	if !max.valid() {
		t.Fatal("maximum rejected")
	}
	var tooMany contract
	if tooMany.selectIDs(b.String()+",8193") == nil {
		t.Fatal("too many selected")
	}
}

func TestSelectionCoverage(t *testing.T) {
	dirs := directories(t)
	s := fresh(t)
	makeStreams := func(c contract) (all [3][]byte) {
		for i, d := range dirs {
			var b bytes.Buffer
			check(t, s.stream(d, i+1, c, &b))
			all[i] = b.Bytes()
		}
		return
	}
	full := contract{total: 3}
	selected := contract{total: 3, only: []uint32{1, 2, 3}}
	if _, err := s.classify(readers(makeStreams(full)), selected); err == nil {
		t.Fatal("whole streams accepted as selection")
	}
	if _, err := s.classify(readers(makeStreams(selected)), full); err == nil {
		t.Fatal("selection accepted as whole")
	}
	c := contract{total: 1, only: []uint32{1}}
	all := makeStreams(c)
	if len(all[2]) != 32+4+32 {
		t.Fatal("nonselected state emitted by third node")
	}
	r, err := s.classify(readers(all), c)
	check(t, err)
	if r.Total != 1 || !r.Partial || r.Coverage != "selected_only" || r.Different != 1 || r.Volumes[0].ID != 1 {
		t.Fatal("selection mislabeled")
	}
	other := contract{total: 1, only: []uint32{3}}
	all[2] = makeStreams(other)[2]
	if _, err := s.classify(readers(all), c); err == nil {
		t.Fatal("mixed selected sets accepted")
	}
	unknown := contract{total: 2, only: []uint32{1, 4}}
	if _, err := s.classify(readers(makeStreams(unknown)), unknown); !errors.Is(err, errLayout) {
		t.Fatal("missing global ID accepted")
	}
	put(t, filepath.Join(dirs[0], secret+"2.idx"), []byte{1})
	if _, err := s.classify(readers(makeStreams(c)), c); err != nil {
		t.Fatal("unrelated file invalidated exact set")
	}
	if err := s.stream(dirs[0], 1, contract{total: 1, only: []uint32{2}}, io.Discard); !errors.Is(err, errScan) {
		t.Fatal("selected unsupported accepted")
	}
	fixture(t, dirs[2], 1)
	if _, err := s.classify(readers(makeStreams(c)), c); !errors.Is(err, errLayout) {
		t.Fatal("third copy accepted")
	}
}

func TestSelectionRechecks(t *testing.T) {
	s := fresh(t)
	c := contract{total: 2, only: []uint32{1, 3}}
	for _, which := range []string{"changed", "replaced", "new", "outside"} {
		t.Run(which, func(t *testing.T) {
			d := t.TempDir()
			rows := make([]rec, 4096)
			for i := range rows {
				rows[i] = rec{uint64(i + 1), 1, 5}
			}
			p := fixture(t, d, 1, rows...)
			q := fixture(t, d, 2, rec{1, 1, 3})
			w := &callbackWriter{change: func() {
				switch which {
				case "changed":
					check(t, os.Truncate(p+".idx", 0))
				case "replaced":
					put(t, p+".new", nil)
					check(t, os.Rename(p+".new", p+".idx"))
				case "new":
					fixture(t, d, 3)
				case "outside":
					check(t, os.Truncate(q+".idx", 0))
				}
			}}
			err := s.stream(d, 1, c, w)
			if w.change != nil || (which == "outside") != (err == nil) {
				t.Fatal("incorrect stability outcome", err)
			}
		})
	}
}

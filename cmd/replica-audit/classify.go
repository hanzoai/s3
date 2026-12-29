//go:build linux

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
)

type counts struct {
	ID                                               uint32
	A, B                                             int
	EqualLive, ConflictSize                          uint64
	LiveDeleted, DeletedLive, LiveAbsent, AbsentLive uint64
	BothDeleted, DeletedAbsent, AbsentDeleted        uint64
}

type classification struct {
	Coverage                  string `json:",omitempty"`
	Partial                   bool   `json:",omitempty"`
	Total, Matched, Different int
	Unsupported               int
	UnsupportedIDs            []uint32
	Volumes                   []counts
}

// Merge the streams a token at a time. Count tombstone-only differences
// separately because compaction may discard them without changing live data.
func pair(a, b *source) (counts, error) {
	c := counts{ID: a.id, A: a.node, B: b.node}
	if a.namespace != b.namespace {
		return counts{}, errLayout
	}
	for a.has || b.has {
		switch {
		case !b.has || a.has && order(a.current, b.current) < 0:
			if a.current.deleted() {
				c.DeletedAbsent++
			} else {
				c.LiveAbsent++
			}
			if err := a.next(); err != nil {
				return counts{}, err
			}
		case !a.has || order(a.current, b.current) > 0:
			if b.current.deleted() {
				c.AbsentDeleted++
			} else {
				c.AbsentLive++
			}
			if err := b.next(); err != nil {
				return counts{}, err
			}
		default:
			switch {
			case a.current.deleted() && b.current.deleted():
				c.BothDeleted++
			case a.current.deleted():
				c.DeletedLive++
			case b.current.deleted():
				c.LiveDeleted++
			case a.current != b.current:
				c.ConflictSize++
			default:
				c.EqualLive++
			}
			if err := a.next(); err != nil {
				return counts{}, err
			}
			if err := b.next(); err != nil {
				return counts{}, err
			}
		}
	}
	return c, nil
}

func (s *session) classify(inputs [3]io.Reader, expect contract) (classification, error) {
	if !expect.valid() {
		return classification{}, errLayout
	}
	var sources [3]*source
	for i, r := range inputs {
		src, err := s.open(r, i+1, expect)
		if err != nil {
			return classification{}, err
		}
		sources[i] = src
	}
	out := classification{}
	if expect.only != nil {
		out.Coverage = "selected_only"
		out.Partial = true
	}
	for {
		var id uint32
		for _, src := range sources {
			if src.id != 0 && (id == 0 || src.id < id) {
				id = src.id
			}
		}
		if id == 0 {
			break
		}
		var copies []*source
		for _, src := range sources {
			if src.id == id {
				copies = append(copies, src)
			}
		}
		if len(copies) != 2 || out.Total >= expect.total || copies[0].namespace != copies[1].namespace {
			return classification{}, errLayout
		}
		if expect.only != nil && expect.only[out.Total] != id {
			return classification{}, errLayout
		}
		out.Total++
		if copies[0].stale || copies[1].stale {
			out.Unsupported++
			if out.Unsupported > expect.stale {
				return classification{}, errLayout
			}
			out.UnsupportedIDs = append(out.UnsupportedIDs, id)
			// Consume and validate the peer without classifying either view.
			for _, src := range copies {
				for src.has {
					if err := src.next(); err != nil {
						return classification{}, err
					}
				}
			}
		} else {
			c, err := pair(copies[0], copies[1])
			if err != nil {
				return classification{}, err
			}
			out.Volumes = append(out.Volumes, c)
			if c.LiveDeleted+c.DeletedLive+c.LiveAbsent+c.AbsentLive+c.ConflictSize > 0 {
				out.Different++
			} else {
				out.Matched++
			}
		}
		for _, src := range copies {
			if err := src.advance(); err != nil {
				return classification{}, err
			}
		}
	}
	if out.Total != expect.total || out.Unsupported != expect.stale {
		return classification{}, errLayout
	}
	return out, nil
}

func privateMode(args []string) int {
	code, err := execute(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	return code
}

func execute(args []string) (int, error) {
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var expect contract
	flags.IntVar(&expect.total, "expect", 0, "")
	flags.IntVar(&expect.stale, "expect-stale", 0, "")
	flags.Func("only", "ascending comma-separated volume IDs", expect.selectIDs)
	var dir string
	var node int
	if args[0] == "stream" {
		flags.StringVar(&dir, "dir", "", "")
		flags.IntVar(&node, "node", 0, "")
	}
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || !expect.valid() {
		return 2, errLayout
	}
	if !private(os.Stdin) {
		return 2, errPipe
	}
	var key session
	defer clear(key[:])
	if err := key.read(os.Stdin); err != nil {
		return 2, err
	}
	if args[0] == "stream" {
		if !private(os.Stdout) {
			return 2, errPipe
		}
		if node < 1 || node > 3 || dir == "" {
			return 2, errLayout
		}
		return 0, key.stream(dir, node, expect, os.Stdout)
	}
	var inputs [3]io.Reader
	for i := range inputs {
		f := os.NewFile(uintptr(i+3), "input")
		if f == nil || !private(f) {
			return 2, errPipe
		}
		defer f.Close()
		inputs[i] = f
	}
	result, err := key.classify(inputs, expect)
	if err != nil {
		return 2, err
	}
	if json.NewEncoder(os.Stdout).Encode(result) != nil {
		return 2, errWire
	}
	if result.Unsupported > 0 {
		return 3, nil
	}
	if result.Different > 0 {
		return 1, nil
	}
	return 0, nil
}

//go:build linux

// replica-audit compares live ID and size metadata only, never object contents.
package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
)

type issue struct {
	ID      uint32
	Status  string
	Live    []uint64
	Bytes   []uint64
	Reasons []string `json:",omitempty"`
}
type result struct {
	Total, Matched, Different, Topology, Unstable, Unsupported int
	Issues                                                     []issue
	Reasons                                                    map[string]int `json:",omitempty"`
}

// Preserve legacy reports with no reason. Never echo arbitrary report text.
func validReason(v volume) bool {
	if v.Reason == "" {
		return true
	}
	if v.Status != "unsupported" {
		return false
	}
	switch v.Reason {
	case "partial_sorted_row", "sorted_limit", "sorted_stale_mismatch", "sorted_newer_mismatch", "sorted_order", "sorted_encoding", "sorted_read":
		return true
	case "compaction", "sorted_index", "erasure_coded", "nonregular", "multiple_links",
		"missing_index", "missing_data", "short_data_header", "missing_metadata", "empty_metadata", "metadata_limit",
		"build_offset_width", "partial_index_row", "row_limit", "metadata_decode", "volume_version", "offset_width",
		"replication", "remote", "ec_config", "index_read", "index_short_read", "offset_past_end", "truncated_tail":
		return true
	}
	return false
}

func valid(r report) bool {
	if r.Version != 1 || r.Node < 1 || r.Node > 3 || len(r.Volumes) == 0 || len(r.Volumes) > maxVolumes {
		return false
	}
	var prev uint32
	for _, v := range r.Volumes {
		if v.ID <= prev || !validReason(v) {
			return false
		}
		prev = v.ID
		switch v.Status {
		case "stable":
			d, err := hex.DecodeString(v.Digest)
			if err != nil || len(d) != 32 || v.Live > maxRows || v.Bytes > v.Live*(1<<31-1) {
				return false
			}
		case "unsupported", "unstable":
			if v.Live != 0 || v.Bytes != 0 || v.Digest != "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func compare(reports []report, expect int) (result, bool) {
	nodes := map[int]bool{}
	byID := map[uint32][]volume{}
	if len(reports) != 3 || expect < 1 || expect > maxVolumes {
		return result{}, false
	}
	for _, r := range reports {
		if !valid(r) || nodes[r.Node] {
			return result{}, false
		}
		nodes[r.Node] = true
		for _, v := range r.Volumes {
			byID[v.ID] = append(byID[v.ID], v)
		}
	}
	out := result{Total: len(byID), Reasons: map[string]int{}}
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		copies := byID[id]
		item := issue{ID: id}
		switch {
		case len(copies) != 2:
			out.Topology++
			item.Status = "topology"
		case copies[0].Status == "unstable" || copies[1].Status == "unstable":
			out.Unstable++
			item.Status = "unstable"
		case copies[0].Status != "stable" || copies[1].Status != "stable":
			out.Unsupported++
			item.Status = "unsupported"
		case copies[0] != copies[1]:
			out.Different++
			item.Status = "different"
		default:
			out.Matched++
			continue
		}
		for _, v := range copies {
			if v.Reason != "" {
				item.Reasons = append(item.Reasons, v.Reason)
				out.Reasons[v.Reason]++
			}
			if v.Status == "stable" {
				item.Live = append(item.Live, v.Live)
				item.Bytes = append(item.Bytes, v.Bytes)
			}
		}
		out.Issues = append(out.Issues, item)
	}
	return out, out.Total == expect && out.Matched == expect
}

func readReport(name string) (report, error) {
	const limit = 2 << 20
	f, err := os.Open(name)
	if err != nil {
		return report{}, errScan
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit {
		return report{}, errScan
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var r report
	if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || !valid(r) {
		return report{}, errScan
	}
	return r, nil
}

func run(args []string, w io.Writer) int {
	if len(args) == 0 {
		return 2
	}
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	out := json.NewEncoder(w)
	switch args[0] {
	case "scan":
		path := flags.String("dir", "", "")
		node := flags.Int("node", 0, "")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *path == "" || *node < 1 || *node > 3 {
			return 2
		}
		r, err := scan(*path, *node)
		if err != nil || !valid(r) || out.Encode(r) != nil {
			return 2
		}
		for _, v := range r.Volumes {
			if v.Status != "stable" {
				return 1
			}
		}
		return 0
	case "compare":
		expect := flags.Int("expect", 0, "")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 3 {
			return 2
		}
		var reports []report
		for _, p := range flags.Args() {
			r, err := readReport(p)
			if err != nil {
				return 2
			}
			reports = append(reports, r)
		}
		result, ok := compare(reports, *expect)
		if result.Total == 0 || out.Encode(result) != nil {
			return 2
		}
		if !ok {
			return 1
		}
		return 0
	}
	return 2
}

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "stream" || os.Args[1] == "classify") {
		os.Exit(privateMode(os.Args[1:]))
	}
	code := run(os.Args[1:], os.Stdout)
	if code == 2 {
		fmt.Fprintln(os.Stderr, "invalid inventory, input or I/O error. Use scan -node 1|2|3 -dir DIR or compare -expect N REPORT1 REPORT2 REPORT3")
	}
	os.Exit(code)
}

//go:build linux

package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
)

var (
	errPipe   = errors.New("private pipe or session required")
	errWire   = errors.New("invalid, incomplete or mismatched comparison stream")
	errLayout = errors.New("unexpected replica topology")
)

type session [32]byte
type contract struct {
	total, stale int
	only         []uint32
}

// The canonical representation has at most ten decimal digits and a
// separator per volume. Reject empty and repeated options rather than
// falling back to a whole-directory scan.
func (c *contract) selectIDs(text string) error {
	if c.only != nil || len(text) == 0 || len(text) > 11*maxVolumes-1 {
		return errLayout
	}
	var prev uint32
	for part := range strings.SplitSeq(text, ",") {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != part || uint32(n) <= prev || len(c.only) >= maxVolumes {
			return errLayout
		}
		prev = uint32(n)
		c.only = append(c.only, prev)
	}
	return nil
}

func (c contract) valid() bool {
	return c.total > 0 && c.total <= maxVolumes && c.stale >= 0 && c.stale < c.total &&
		(c.only == nil || (len(c.only) == c.total && c.stale == 0))
}

func (c contract) allowed(v volume) bool {
	return v.Status == "stable" || (c.stale > 0 && v.Status == "unsupported" && v.Reason == "sorted_stale_mismatch")
}

const staleMarker = ^uint32(0)

func private(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0
}
func (s *session) read(r io.Reader) error {
	if _, err := io.ReadFull(r, s[:]); err != nil || *s == (session{}) || !atEOF(r) {
		return errPipe
	}
	return nil
}
func atEOF(r io.Reader) bool {
	var b [1]byte
	_, err := io.ReadFull(r, b[:])
	return err == io.EOF
}

// Domain separation binds both sides to the same version, node slot and
// global coverage contract. An independent trailer authenticates all frames.
func (s *session) header(node int, expect contract) []byte {
	h := hmac.New(sha256.New, s[:])
	h.Write([]byte("replica-audit/1/header"))
	var b [12]byte
	binary.BigEndian.PutUint32(b[:4], uint32(node))
	binary.BigEndian.PutUint32(b[4:], uint32(expect.total))
	binary.BigEndian.PutUint32(b[8:], uint32(expect.stale))
	h.Write(b[:])
	// Preserve the whole-inventory wire contract byte for byte. Selection
	// binds the complete ordered set, even on hosts with no selected files.
	if expect.only != nil {
		h.Write([]byte("/only"))
		for _, id := range expect.only {
			binary.BigEndian.PutUint32(b[:4], id)
			h.Write(b[:4])
		}
	}
	return h.Sum(nil)
}
func (s *session) mac(header []byte) hash.Hash {
	h := hmac.New(sha256.New, s[:])
	h.Write([]byte("replica-audit/1/stream"))
	h.Write(header)
	return h
}

// Fixed-width binary record. The first half blinds the ID. The second
// binds its live size to that ID or is all zero for an explicit deletion.
// Tags are unique to the session and volume. Neither order nor token
// equality can link unrelated volumes or independent sessions.
type token [32]byte

func (t token) deleted() bool { return [16]byte(t[16:]) == [16]byte{} }
func order(a, b token) int    { return bytes.Compare(a[:16], b[:16]) }

func (s *session) frame(w io.Writer, v volume, base string, rows []row, buf []token) error {
	id := v.ID
	var header [24]byte
	binary.BigEndian.PutUint32(header[:4], id)
	binary.BigEndian.PutUint32(header[4:8], uint32(len(rows)))
	if v.Status != "stable" {
		binary.BigEndian.PutUint32(header[4:8], staleMarker)
		rows = nil
	}
	h := hmac.New(sha256.New, s[:])
	h.Write([]byte("replica-audit/1/namespace"))
	h.Write([]byte(base))
	var digest [32]byte
	copy(header[8:], h.Sum(digest[:0])[:16])
	if _, err := w.Write(header[:]); err != nil {
		return errWire
	}
	var input [17]byte
	binary.BigEndian.PutUint32(input[1:5], id)
	buf = buf[:len(rows)]
	for i, x := range rows {
		t := &buf[i]
		input[0] = 1
		binary.BigEndian.PutUint64(input[5:13], uint64(x.id))
		h.Reset()
		h.Write(input[:13])
		copy(t[:16], h.Sum(digest[:0])[:16])
		if x.size.IsDeleted() {
			clear(t[16:])
			continue
		}
		input[0] = 2
		binary.BigEndian.PutUint32(input[13:], uint32(x.size))
		h.Reset()
		h.Write(input[:])
		copy(t[16:], h.Sum(digest[:0])[:16])
		if t.deleted() {
			return errWire
		}
	}
	slices.SortFunc(buf, order)
	for i := range buf {
		if i > 0 && order(buf[i-1], buf[i]) >= 0 {
			return errWire
		}
		if _, err := w.Write(buf[i][:]); err != nil {
			return errWire
		}
	}
	return nil
}

func (s *session) stream(dir string, node int, expect contract, out io.Writer) error {
	if !expect.valid() {
		return errLayout
	}
	header := s.header(node, expect)
	if _, err := out.Write(header); err != nil {
		return errWire
	}
	mac := s.mac(header)
	w := bufio.NewWriterSize(io.MultiWriter(out, mac), 64<<10)
	buf := make([]token, maxRows)
	count := 0
	report, err := scanWith(dir, node, expect.only, func(v volume, base string, rows []row) error {
		count++
		if count > expect.total {
			return errLayout
		}
		if !expect.allowed(v) {
			return errScan
		}
		return s.frame(w, v, base, rows, buf)
	})
	if err != nil {
		return err
	}
	// Never release a valid trailer until the final inventory confirms
	// every earlier observation remained stable.
	for _, v := range report.Volumes {
		if !expect.allowed(v) {
			return errScan
		}
	}
	if _, err = w.Write([]byte{0, 0, 0, 0}); err != nil || w.Flush() != nil {
		return errWire
	}
	if _, err = out.Write(mac.Sum(nil)); err != nil {
		return errWire
	}
	return nil
}

type source struct {
	allowEmpty bool
	node       int
	raw        *bufio.Reader
	mac        hash.Hash
	r          io.Reader
	id, left   uint32
	namespace  [16]byte
	current    token
	has        bool
	stale      bool
}

func matches(r io.Reader, want []byte) bool {
	var b [32]byte
	_, err := io.ReadFull(r, b[:])
	return err == nil && hmac.Equal(b[:], want)
}

func (s *session) open(in io.Reader, node int, expect contract) (*source, error) {
	header := s.header(node, expect)
	if !matches(in, header) {
		return nil, errWire
	}
	raw := bufio.NewReaderSize(in, 64<<10)
	mac := s.mac(header)
	src := &source{node: node, raw: raw, mac: mac, r: io.TeeReader(raw, mac), allowEmpty: expect.only != nil}
	return src, src.advance()
}

func (src *source) advance() error {
	var b [4]byte
	if _, err := io.ReadFull(src.r, b[:]); err != nil {
		return errWire
	}
	id := binary.BigEndian.Uint32(b[:])
	if id == 0 {
		if (src.id == 0 && !src.allowEmpty) || !matches(src.raw, src.mac.Sum(nil)) || !atEOF(src.raw) {
			return errWire
		}
		src.id = 0
		return nil
	}
	if id <= src.id {
		return errWire
	}
	src.id = id
	if _, err := io.ReadFull(src.r, b[:]); err != nil {
		return errWire
	}
	src.left = binary.BigEndian.Uint32(b[:])
	src.stale = src.left == staleMarker
	if src.stale {
		src.left = 0
	}
	if src.left > maxRows {
		return errWire
	}
	if _, err := io.ReadFull(src.r, src.namespace[:]); err != nil {
		return errWire
	}
	src.has = false
	return src.next()
}

func (src *source) next() error {
	if src.left == 0 {
		src.has = false
		return nil
	}
	previous := src.current
	if _, err := io.ReadFull(src.r, src.current[:]); err != nil || src.has && order(previous, src.current) >= 0 {
		return errWire
	}
	src.has = true
	src.left--
	return nil
}

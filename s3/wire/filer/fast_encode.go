// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package filerwire

import (
	"encoding/binary"

	zap "zap-proto.io/go"
)

func align8(n int) int {
	return (n + 7) &^ 7
}

// flatEnc writes a ZAP v1 message directly into an exact-sized byte slice in
// one pass without zap.Builder's intermediate byte-slice double copies or
// incremental slice reallocations.
type flatEnc struct {
	buf  []byte
	tail int
}

func newFlatEnc(totalSize, fixedSize int) flatEnc {
	buf := make([]byte, totalSize)
	buf[0] = 'Z'
	buf[1] = 'A'
	buf[2] = 'P'
	buf[3] = 0
	binary.LittleEndian.PutUint16(buf[4:6], zap.Version1)
	binary.LittleEndian.PutUint32(buf[8:12], zap.HeaderSize)
	return flatEnc{buf: buf, tail: zap.HeaderSize + fixedSize}
}

func (e *flatEnc) finish() []byte {
	binary.LittleEndian.PutUint32(e.buf[12:16], uint32(e.tail))
	return e.buf[:e.tail]
}

func (e *flatEnc) setBool(off int, v bool) {
	if v {
		e.buf[zap.HeaderSize+off] = 1
	}
}

func (e *flatEnc) setUint32(off int, v uint32) {
	if v != 0 {
		binary.LittleEndian.PutUint32(e.buf[zap.HeaderSize+off:], v)
	}
}

func (e *flatEnc) setInt32(off int, v int32) {
	if v != 0 {
		binary.LittleEndian.PutUint32(e.buf[zap.HeaderSize+off:], uint32(v))
	}
}

func (e *flatEnc) setUint64(off int, v uint64) {
	if v != 0 {
		binary.LittleEndian.PutUint64(e.buf[zap.HeaderSize+off:], v)
	}
}

func (e *flatEnc) setInt64(off int, v int64) {
	if v != 0 {
		binary.LittleEndian.PutUint64(e.buf[zap.HeaderSize+off:], uint64(v))
	}
}

func (e *flatEnc) setText(off int, s string) {
	if len(s) == 0 {
		return
	}
	fieldAbs := zap.HeaderSize + off
	pos := e.tail
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(pos-fieldAbs))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(len(s)))
	copy(e.buf[pos:], s)
	e.tail = pos + len(s)
}

func (e *flatEnc) setBytes(off int, b []byte) {
	if len(b) == 0 {
		return
	}
	fieldAbs := zap.HeaderSize + off
	pos := e.tail
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(pos-fieldAbs))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(len(b)))
	copy(e.buf[pos:], b)
	e.tail = pos + len(b)
}

func childEmbedSize(curSize int, child []byte) int {
	if len(child) < zap.HeaderSize {
		return curSize
	}
	rootOff := int(binary.LittleEndian.Uint32(child[8:12]))
	if rootOff < zap.HeaderSize || rootOff >= len(child) {
		return curSize
	}
	return align8(curSize) + (len(child) - zap.HeaderSize)
}

func (e *flatEnc) setNestedObject(off int, child []byte) {
	if len(child) < zap.HeaderSize {
		return
	}
	rootOff := int(binary.LittleEndian.Uint32(child[8:12]))
	if rootOff < zap.HeaderSize || rootOff >= len(child) {
		return
	}
	e.tail = align8(e.tail)
	base := e.tail
	n := copy(e.buf[base:], child[zap.HeaderSize:])
	e.tail = base + n
	objOff := base + (rootOff - zap.HeaderSize)
	fieldAbs := zap.HeaderSize + off
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(int32(objOff-fieldAbs)))
}

func objectListSize(curSize int, elems [][]byte) int {
	if len(elems) == 0 {
		return curSize
	}
	n := align8(curSize)
	for _, el := range elems {
		n += 4 + len(el)
	}
	return n
}

func (e *flatEnc) setObjectList(off int, elems [][]byte) {
	if len(elems) == 0 {
		return
	}
	e.tail = align8(e.tail)
	listStart := e.tail
	for _, el := range elems {
		binary.LittleEndian.PutUint32(e.buf[e.tail:], uint32(len(el)))
		e.tail += 4
		copy(e.buf[e.tail:], el)
		e.tail += len(el)
	}
	fieldAbs := zap.HeaderSize + off
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(int32(listStart-fieldAbs)))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(len(elems)))
}

func int32ListSize(curSize int, vals []int32) int {
	if len(vals) == 0 {
		return curSize
	}
	return align8(curSize) + len(vals)*4
}

func (e *flatEnc) setInt32List(off int, vals []int32) {
	if len(vals) == 0 {
		return
	}
	e.tail = align8(e.tail)
	listStart := e.tail
	for _, v := range vals {
		binary.LittleEndian.PutUint32(e.buf[e.tail:], uint32(v))
		e.tail += 4
	}
	fieldAbs := zap.HeaderSize + off
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(int32(listStart-fieldAbs)))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(len(vals)))
}

func stringListSize(curSize int, vals []string) int {
	if len(vals) == 0 {
		return curSize
	}
	n := align8(curSize)
	for _, s := range vals {
		n += 4 + zap.HeaderSize + 8 + len(s)
	}
	return n
}

func (e *flatEnc) setStringList(off int, vals []string) {
	if len(vals) == 0 {
		return
	}
	e.tail = align8(e.tail)
	listStart := e.tail
	for _, s := range vals {
		subLen := zap.HeaderSize + 8 + len(s)
		binary.LittleEndian.PutUint32(e.buf[e.tail:], uint32(subLen))
		sub := e.buf[e.tail+4 : e.tail+4+subLen]
		sub[0] = 'Z'
		sub[1] = 'A'
		sub[2] = 'P'
		sub[3] = 0
		binary.LittleEndian.PutUint16(sub[4:6], zap.Version1)
		binary.LittleEndian.PutUint32(sub[8:12], zap.HeaderSize)
		binary.LittleEndian.PutUint32(sub[12:16], uint32(subLen))
		if len(s) > 0 {
			binary.LittleEndian.PutUint32(sub[zap.HeaderSize:], 8)
			binary.LittleEndian.PutUint32(sub[zap.HeaderSize+4:], uint32(len(s)))
			copy(sub[zap.HeaderSize+8:], s)
		}
		e.tail += 4 + subLen
	}
	fieldAbs := zap.HeaderSize + off
	binary.LittleEndian.PutUint32(e.buf[fieldAbs:], uint32(int32(listStart-fieldAbs)))
	binary.LittleEndian.PutUint32(e.buf[fieldAbs+4:], uint32(len(vals)))
}

package s3server

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"hanzo.ai/ha/lease"
	"zap-proto.io/go/transport"
)

// Native hanzod Pure-PQ binary ZAP lease wire constants (1-to-1 with daemon/src/ha/quasar_zap.rs).
const (
	s3ZapOpLeaseGet        uint16 = 0x40
	s3ZapOpLeaseGetResp    uint16 = 0x41
	s3ZapOpLeaseCreate     uint16 = 0x42
	s3ZapOpLeaseCreateResp uint16 = 0x43
	s3ZapOpLeaseCAS        uint16 = 0x44
	s3ZapOpLeaseCASResp    uint16 = 0x45

	s3ZapLeaseErrOK          uint8 = 0
	s3ZapLeaseErrConflict    uint8 = 1
	s3ZapLeaseErrStaleEpoch  uint8 = 2
	s3ZapLeaseErrInvalidKey  uint8 = 3
	s3ZapLeaseErrUnavailable uint8 = 4
	s3ZapLeaseErrMalformed   uint8 = 5

	s3ZapWireVersion2      uint16 = 2
	s3ZapHeaderSize               = 16
	s3ZapMaxNodeIDLen             = 60
	s3ZapCorrelatedHdrSize        = 8
	s3ZapReqFlagReq        uint32 = 1
	s3ZapReqFlagResp       uint32 = 2
	s3ZapMaxFrameSize             = 4 * 1024 * 1024
	s3ZapDefaultPort              = "9999"
)

func isZAPSchemeEndpoint(ep string) bool {
	low := strings.ToLower(strings.TrimSpace(ep))
	if strings.HasPrefix(low, "zap+pq://") || strings.HasPrefix(low, "zap+purepq://") || strings.HasPrefix(low, "zap://") {
		return true
	}
	if !strings.Contains(low, "://") {
		if _, port, err := net.SplitHostPort(low); err == nil && (port == s3ZapDefaultPort || port == "9182") {
			return true
		}
	}
	return false
}

func normalizeS3ZAPEndpoint(raw string) string {
	ep := strings.TrimSpace(raw)
	if ep == "" {
		return ""
	}
	for _, pfx := range []string{"zap+purepq://", "zap+pq://", "zap://", "https://", "http://"} {
		if strings.HasPrefix(strings.ToLower(ep), pfx) {
			ep = ep[len(pfx):]
			break
		}
	}
	if i := strings.IndexByte(ep, '/'); i >= 0 {
		ep = ep[:i]
	}
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		return net.JoinHostPort(strings.Trim(ep, "[]"), s3ZapDefaultPort)
	}
	if port == "9183" || port == "2379" {
		port = s3ZapDefaultPort
	}
	return net.JoinHostPort(host, port)
}

type s3ZapLeaseWireResp struct {
	OK      bool
	Exists  bool
	ErrCode uint8
	ModRev  int64
	Value   []byte
	Err     string
}

func (s *HanzodStore) doZAP(ctx context.Context, reqOp, expectedRespOp uint16, payload []byte) (int, hanzodLeaseResp, error) {
	var lastErr error
	for _, rawEp := range s.orderedEndpoints() {
		if ctx.Err() != nil {
			return 0, hanzodLeaseResp{}, ctx.Err()
		}
		addr := normalizeS3ZAPEndpoint(rawEp)
		resp, err := s.doSingleZAP(ctx, addr, reqOp, expectedRespOp, payload)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", addr, err)
			s.advanceEndpoint()
			continue
		}
		if !resp.OK && resp.ErrCode == s3ZapLeaseErrUnavailable {
			lastErr = fmt.Errorf("%s: unavailable: %s", addr, resp.Err)
			s.advanceEndpoint()
			continue
		}
		out := hanzodLeaseResp{
			OK:     resp.OK,
			Exists: resp.Exists,
			ModRev: resp.ModRev,
			Value:  json.RawMessage(resp.Value),
			Error:  resp.Err,
		}
		if resp.OK {
			return 200, out, nil
		}
		if resp.ErrCode == s3ZapLeaseErrConflict || resp.ErrCode == s3ZapLeaseErrStaleEpoch {
			return 409, out, nil
		}
		return 400, out, fmt.Errorf("hanzod zap op 0x%x failed (code=%d): %s", reqOp, resp.ErrCode, resp.Err)
	}
	if lastErr == nil {
		lastErr = lease.ErrQuorumLost
	}
	return 0, hanzodLeaseResp{}, fmt.Errorf("%w: %v", lease.ErrQuorumLost, lastErr)
}

func (s *HanzodStore) closeZAPConnLocked() {
	if s.zapConn != nil {
		_ = s.zapConn.Close()
		s.zapConn = nil
		s.zapConnAddr = ""
	}
}

func (s *HanzodStore) dialZAPConnLocked(ctx context.Context, addr string) (net.Conn, error) {
	deadline := time.Now().Add(s.timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: s.timeout, KeepAlive: 30 * time.Second},
		Config:    s.zapTLS.Clone(),
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial Pure-PQ ZAP: %w", err)
	}
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: non-TLS connection from Pure-PQ dialer", transport.ErrPurePQRequired)
	}
	cs := tlsConn.ConnectionState()
	if err := transport.VerifyPurePQTLSState(&cs); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("verify Pure-PQ ZAP state: %w", err)
	}
	_ = conn.SetDeadline(deadline)
	if err := s3WriteLEFrame(conn, s3EncodeZAPNodeIDHandshake(s.nodeID)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write ZAP handshake: %w", err)
	}
	peerHS, err := s3ReadLEFrame(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read ZAP handshake: %w", err)
	}
	if _, ok := s3DecodeZAPNodeIDHandshake(peerHS); !ok {
		_ = conn.Close()
		return nil, errors.New("invalid ZAP peer handshake")
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func (s *HanzodStore) exchangeZAPLocked(ctx context.Context, conn net.Conn, reqOp, expectedRespOp uint16, payload []byte) (s3ZapLeaseWireResp, error) {
	deadline := time.Now().Add(s.timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	corrID := s.corrID.Add(1)
	frame := s3WrapZAPCorrelated(corrID, s3ZapReqFlagReq, s3EncodeZAPRaw(reqOp, payload))
	if err := s3WriteLEFrame(conn, frame); err != nil {
		return s3ZapLeaseWireResp{}, fmt.Errorf("write ZAP lease req 0x%x: %w", reqOp, err)
	}
	for {
		raw, err := s3ReadLEFrame(conn)
		if err != nil {
			return s3ZapLeaseWireResp{}, fmt.Errorf("read ZAP lease resp: %w", err)
		}
		gotCorr, flag, inner, ok := s3UnwrapZAPCorrelated(raw)
		if !ok || flag != s3ZapReqFlagResp || gotCorr != corrID {
			continue
		}
		op, rpay, ok := s3DecodeZAPRaw(inner)
		if !ok {
			return s3ZapLeaseWireResp{}, errors.New("malformed ZAP frame")
		}
		if op != expectedRespOp {
			return s3ZapLeaseWireResp{}, fmt.Errorf("unexpected ZAP resp op 0x%x (want 0x%x)", op, expectedRespOp)
		}
		parsed, ok := s3DecodeZAPLeaseResp(rpay)
		if !ok {
			return s3ZapLeaseWireResp{}, errors.New("malformed binary lease resp")
		}
		return parsed, nil
	}
}

func (s *HanzodStore) doSingleZAP(ctx context.Context, addr string, reqOp, expectedRespOp uint16, payload []byte) (s3ZapLeaseWireResp, error) {
	s.connMu.Lock()
	defer s.connMu.Unlock()

	for attempt := 0; attempt < 2; attempt++ {
		reused := false
		if s.zapConn == nil || s.zapConnAddr != addr {
			s.closeZAPConnLocked()
			conn, err := s.dialZAPConnLocked(ctx, addr)
			if err != nil {
				return s3ZapLeaseWireResp{}, err
			}
			s.zapConn = conn
			s.zapConnAddr = addr
		} else {
			reused = true
		}
		resp, err := s.exchangeZAPLocked(ctx, s.zapConn, reqOp, expectedRespOp, payload)
		if err == nil {
			return resp, nil
		}
		s.closeZAPConnLocked()
		// A kept connection may have been closed by the server, so ask once more
		// on a new one. A server that did not answer in time is not asked again:
		// the lease renewal waits for this lock.
		if !reused || ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded) {
			return s3ZapLeaseWireResp{}, err
		}
	}
	return s3ZapLeaseWireResp{}, errors.New("zap lease rpc failed after reconnect")
}

func s3ZAPNodeID() string {
	host, _ := os.Hostname()
	if strings.TrimSpace(host) != "" {
		return "s3-ha-" + strings.TrimSpace(host)
	}
	return "s3-ha"
}

func s3EncodeLeaseGetReq(key string) []byte {
	out := make([]byte, 2+len(key))
	binary.LittleEndian.PutUint16(out[0:2], uint16(len(key)))
	copy(out[2:], key)
	return out
}

func s3EncodeLeaseCreateReq(key, service string, value []byte) []byte {
	out := make([]byte, 2+len(key)+2+len(service)+4+len(value))
	pos := 0
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(key)))
	pos += 2
	copy(out[pos:], key)
	pos += len(key)
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(service)))
	pos += 2
	copy(out[pos:], service)
	pos += len(service)
	binary.LittleEndian.PutUint32(out[pos:pos+4], uint32(len(value)))
	pos += 4
	copy(out[pos:], value)
	return out
}

func s3EncodeLeaseCASReq(key string, expectedModRev int64, service string, value []byte) []byte {
	out := make([]byte, 2+len(key)+8+2+len(service)+4+len(value))
	pos := 0
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(key)))
	pos += 2
	copy(out[pos:], key)
	pos += len(key)
	binary.LittleEndian.PutUint64(out[pos:pos+8], uint64(expectedModRev))
	pos += 8
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(service)))
	pos += 2
	copy(out[pos:], service)
	pos += len(service)
	binary.LittleEndian.PutUint32(out[pos:pos+4], uint32(len(value)))
	pos += 4
	copy(out[pos:], value)
	return out
}

func s3DecodeZAPLeaseResp(raw []byte) (s3ZapLeaseWireResp, bool) {
	if len(raw) < 15 {
		return s3ZapLeaseWireResp{}, false
	}
	okVal := raw[0] != 0
	exists := raw[1] != 0
	errCode := raw[2]
	modRev := int64(binary.LittleEndian.Uint64(raw[3:11]))
	vlen := int(binary.LittleEndian.Uint32(raw[11:15]))
	pos := 15
	if vlen < 0 || len(raw) < pos+vlen+2 {
		return s3ZapLeaseWireResp{}, false
	}
	val := make([]byte, vlen)
	copy(val, raw[pos:pos+vlen])
	pos += vlen
	elen := int(binary.LittleEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	if len(raw) < pos+elen {
		return s3ZapLeaseWireResp{}, false
	}
	return s3ZapLeaseWireResp{
		OK:      okVal,
		Exists:  exists,
		ErrCode: errCode,
		ModRev:  modRev,
		Value:   val,
		Err:     string(raw[pos : pos+elen]),
	}, true
}

func s3WriteLEFrame(w io.Writer, frame []byte) error {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(frame)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(frame)
	return err
}

func s3ReadLEFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || int(n) > s3ZapMaxFrameSize {
		return nil, fmt.Errorf("invalid ZAP frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func s3EncodeZAPNodeIDHandshake(nodeID string) []byte {
	n := len(nodeID)
	if n > s3ZapMaxNodeIDLen {
		n = s3ZapMaxNodeIDLen
	}
	buf := make([]byte, s3ZapHeaderSize+64)
	copy(buf[0:4], "ZAP\x00")
	binary.LittleEndian.PutUint16(buf[4:6], s3ZapWireVersion2)
	binary.LittleEndian.PutUint16(buf[6:8], 0)
	binary.LittleEndian.PutUint32(buf[8:12], s3ZapHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(len(buf)))
	copy(buf[s3ZapHeaderSize:s3ZapHeaderSize+n], nodeID[:n])
	binary.LittleEndian.PutUint32(buf[s3ZapHeaderSize+s3ZapMaxNodeIDLen:s3ZapHeaderSize+64], uint32(n))
	return buf
}

func s3DecodeZAPNodeIDHandshake(raw []byte) (string, bool) {
	if len(raw) < s3ZapHeaderSize+64 || string(raw[0:4]) != "ZAP\x00" {
		return "", false
	}
	ver := binary.LittleEndian.Uint16(raw[4:6])
	if ver != 1 && ver != s3ZapWireVersion2 {
		return "", false
	}
	rootOff := int(binary.LittleEndian.Uint32(raw[8:12]))
	totalSz := int(binary.LittleEndian.Uint32(raw[12:16]))
	if totalSz < s3ZapHeaderSize || totalSz > len(raw) || rootOff+64 > totalSz {
		return "", false
	}
	idLen := int(binary.LittleEndian.Uint32(raw[rootOff+s3ZapMaxNodeIDLen : rootOff+64]))
	if idLen == 0 || idLen > s3ZapMaxNodeIDLen {
		return "", false
	}
	return string(raw[rootOff : rootOff+idLen]), true
}

func s3EncodeZAPRaw(op uint16, payload []byte) []byte {
	total := s3ZapHeaderSize + 8 + len(payload)
	buf := make([]byte, total)
	copy(buf[0:4], "ZAP\x00")
	binary.LittleEndian.PutUint16(buf[4:6], s3ZapWireVersion2)
	binary.LittleEndian.PutUint16(buf[6:8], op<<8)
	binary.LittleEndian.PutUint32(buf[8:12], s3ZapHeaderSize)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(total))
	if len(payload) > 0 {
		binary.LittleEndian.PutUint32(buf[s3ZapHeaderSize:s3ZapHeaderSize+4], 8)
		binary.LittleEndian.PutUint32(buf[s3ZapHeaderSize+4:s3ZapHeaderSize+8], uint32(len(payload)))
		copy(buf[s3ZapHeaderSize+8:], payload)
	}
	return buf
}

func s3DecodeZAPRaw(raw []byte) (uint16, []byte, bool) {
	if len(raw) < s3ZapHeaderSize+8 || string(raw[0:4]) != "ZAP\x00" {
		return 0, nil, false
	}
	ver := binary.LittleEndian.Uint16(raw[4:6])
	if ver != 1 && ver != s3ZapWireVersion2 {
		return 0, nil, false
	}
	flags := binary.LittleEndian.Uint16(raw[6:8])
	rootOff := int(binary.LittleEndian.Uint32(raw[8:12]))
	totalSz := int(binary.LittleEndian.Uint32(raw[12:16]))
	if totalSz < s3ZapHeaderSize+8 || totalSz > len(raw) || rootOff+8 > totalSz {
		return 0, nil, false
	}
	op := flags >> 8
	relOff := int(int32(binary.LittleEndian.Uint32(raw[rootOff : rootOff+4])))
	length := int(binary.LittleEndian.Uint32(raw[rootOff+4 : rootOff+8]))
	if length == 0 {
		return op, nil, true
	}
	start := rootOff + relOff
	end := start + length
	if start < s3ZapHeaderSize || end > totalSz {
		return 0, nil, false
	}
	out := make([]byte, length)
	copy(out, raw[start:end])
	return op, out, true
}

func s3WrapZAPCorrelated(corrID, flag uint32, zapMsg []byte) []byte {
	out := make([]byte, s3ZapCorrelatedHdrSize+len(zapMsg))
	binary.LittleEndian.PutUint32(out[0:4], corrID)
	binary.LittleEndian.PutUint32(out[4:8], flag)
	copy(out[s3ZapCorrelatedHdrSize:], zapMsg)
	return out
}

func s3UnwrapZAPCorrelated(frame []byte) (uint32, uint32, []byte, bool) {
	if len(frame) < s3ZapCorrelatedHdrSize+s3ZapHeaderSize {
		return 0, 0, nil, false
	}
	flag := binary.LittleEndian.Uint32(frame[4:8])
	if flag != s3ZapReqFlagReq && flag != s3ZapReqFlagResp {
		return 0, 0, nil, false
	}
	if string(frame[8:12]) != "ZAP\x00" {
		return 0, 0, nil, false
	}
	corrID := binary.LittleEndian.Uint32(frame[0:4])
	return corrID, flag, frame[s3ZapCorrelatedHdrSize:], true
}

package s3server

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"net"
	"sync"
	"testing"
	"time"

	"hanzo.ai/ha/lease"
)

func encodeTestS3ZAPLeaseResp(ok, exists bool, errCode uint8, modRev int64, val []byte, errMsg string) []byte {
	out := make([]byte, 1+1+1+8+4+len(val)+2+len(errMsg))
	if ok {
		out[0] = 1
	}
	if exists {
		out[1] = 1
	}
	out[2] = errCode
	binary.LittleEndian.PutUint64(out[3:11], uint64(modRev))
	binary.LittleEndian.PutUint32(out[11:15], uint32(len(val)))
	copy(out[15:15+len(val)], val)
	pos := 15 + len(val)
	binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(len(errMsg)))
	copy(out[pos+2:], errMsg)
	return out
}

func startTestS3PurePQZAPServer(t *testing.T, srvTLS *tls.Config) (string, func()) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatal(err)
	}
	serveTestS3PurePQZAP(ln)
	return ln.Addr().String(), func() { _ = ln.Close() }
}

// serveTestS3PurePQZAP answers lease requests on ln until it is closed.
func serveTestS3PurePQZAP(ln net.Listener) {
	var (
		mu      sync.Mutex
		rev     int64
		records = map[string]struct {
			modRev int64
			val    []byte
		}{}
	)
	handle := func(c net.Conn) {
		defer c.Close()
		hs, err := s3ReadLEFrame(c)
		if err != nil {
			return
		}
		if _, ok := s3DecodeZAPNodeIDHandshake(hs); !ok {
			return
		}
		_ = s3WriteLEFrame(c, s3EncodeZAPNodeIDHandshake("mock-hanzod"))
		for {
			raw, err := s3ReadLEFrame(c)
			if err != nil {
				return
			}
			corrID, flag, inner, ok := s3UnwrapZAPCorrelated(raw)
			if !ok || flag != s3ZapReqFlagReq {
				continue
			}
			op, pay, ok := s3DecodeZAPRaw(inner)
			if !ok {
				continue
			}
			var respOp uint16
			var rpay []byte
			switch op {
			case s3ZapOpLeaseGet:
				respOp = s3ZapOpLeaseGetResp
				klen := int(binary.LittleEndian.Uint16(pay[0:2]))
				key := string(pay[2 : 2+klen])
				mu.Lock()
				rec, exists := records[key]
				mu.Unlock()
				if !exists {
					rpay = encodeTestS3ZAPLeaseResp(true, false, s3ZapLeaseErrOK, 0, nil, "")
				} else {
					rpay = encodeTestS3ZAPLeaseResp(true, true, s3ZapLeaseErrOK, rec.modRev, rec.val, "")
				}
			case s3ZapOpLeaseCreate:
				respOp = s3ZapOpLeaseCreateResp
				pos := 0
				klen := int(binary.LittleEndian.Uint16(pay[pos : pos+2]))
				pos += 2
				key := string(pay[pos : pos+klen])
				pos += klen
				slen := int(binary.LittleEndian.Uint16(pay[pos : pos+2]))
				pos += 2 + slen
				vlen := int(binary.LittleEndian.Uint32(pay[pos : pos+4]))
				pos += 4
				val := append([]byte(nil), pay[pos:pos+vlen]...)
				mu.Lock()
				if cur, exists := records[key]; exists {
					rpay = encodeTestS3ZAPLeaseResp(false, true, s3ZapLeaseErrConflict, cur.modRev, cur.val, "exists")
				} else {
					rev++
					records[key] = struct {
						modRev int64
						val    []byte
					}{modRev: rev, val: val}
					rpay = encodeTestS3ZAPLeaseResp(true, true, s3ZapLeaseErrOK, rev, val, "")
				}
				mu.Unlock()
			case s3ZapOpLeaseCAS:
				respOp = s3ZapOpLeaseCASResp
				pos := 0
				klen := int(binary.LittleEndian.Uint16(pay[pos : pos+2]))
				pos += 2
				key := string(pay[pos : pos+klen])
				pos += klen
				expRev := int64(binary.LittleEndian.Uint64(pay[pos : pos+8]))
				pos += 8
				slen := int(binary.LittleEndian.Uint16(pay[pos : pos+2]))
				pos += 2 + slen
				vlen := int(binary.LittleEndian.Uint32(pay[pos : pos+4]))
				pos += 4
				val := append([]byte(nil), pay[pos:pos+vlen]...)
				mu.Lock()
				cur, exists := records[key]
				if !exists || cur.modRev != expRev {
					rpay = encodeTestS3ZAPLeaseResp(false, exists, s3ZapLeaseErrConflict, cur.modRev, cur.val, "conflict")
				} else {
					var prevMap, nextMap map[string]any
					_ = json.Unmarshal(cur.val, &prevMap)
					_ = json.Unmarshal(val, &nextMap)
					rev++
					records[key] = struct {
						modRev int64
						val    []byte
					}{modRev: rev, val: val}
					rpay = encodeTestS3ZAPLeaseResp(true, true, s3ZapLeaseErrOK, rev, val, "")
				}
				mu.Unlock()
			}
			_ = s3WriteLEFrame(c, s3WrapZAPCorrelated(corrID, s3ZapReqFlagResp, s3EncodeZAPRaw(respOp, rpay)))
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(c)
		}
	}()
}

func TestHanzodNormalizeS3ZAPEndpoint(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"dgx.zt", "dgx.zt:9999"},
		{"zap://dgx.zt", "dgx.zt:9999"},
		{"zap+pq://dgx.zt", "dgx.zt:9999"},
		{"zap+purepq://dgx.zt", "dgx.zt:9999"},
		{"zap://dgx.zt/v1/ha", "dgx.zt:9999"},
		{"zap://[::1]", "[::1]:9999"},
		{"zap+pq://dgx.zt:9999", "dgx.zt:9999"},
		{"zap://dgx.zt:18901", "dgx.zt:18901"},
		{"zap://dgx.zt:9999", "dgx.zt:9999"},
		{"zap://[::1]:9999", "[::1]:9999"},
	}
	for _, tc := range cases {
		if !IsHanzodEndpoint(tc.raw) {
			t.Fatalf("IsHanzodEndpoint(%q) = false, want true", tc.raw)
		}
		if got := normalizeS3ZAPEndpoint(tc.raw); got != tc.want {
			t.Fatalf("normalizeS3ZAPEndpoint(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if !IsHanzodEndpoint("dgx.zt:9999") {
		t.Fatal("expected bare :9999 to be recognized as HanzodEndpoint")
	}
	if IsHanzodEndpoint("10.0.0.19:8080") {
		t.Fatal("expected non-9999 bare host:port not to be recognized as HanzodEndpoint")
	}
}

func TestHanzodStorePurePQZAP(t *testing.T) {
	if !IsHanzodEndpoint("zap+pq://dgx.zt:9999") {
		t.Fatal("expected zap+pq:// to be recognized as HanzodEndpoint")
	}
	if !IsHanzodEndpoint("dgx.zt") {
		t.Fatal("expected bare .zt host to be recognized as HanzodEndpoint")
	}

	pki := mintServerTestMLDSA65PKI(t, "hanzo-pq-zap.internal")
	srvTLS := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		Certificates:           []tls.Certificate{pki.serverCert},
		ClientCAs:              pki.caPool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
	}
	cliTLS := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024},
		Certificates:           []tls.Certificate{pki.clientCert},
		RootCAs:                pki.caPool,
		ServerName:             "hanzo-pq-zap.internal",
		SessionTicketsDisabled: true,
	}
	addr, stop := startTestS3PurePQZAPServer(t, srvTLS)
	defer stop()

	store, err := NewHanzodStore(HanzodStoreConfig{
		Endpoints: []string{"zap+pq://127.0.0.1:1", "zap+pq://" + addr},
		Service:   "s3",
		TLSConfig: cliTLS,
		PurePQ:    true,
	})
	if err != nil {
		t.Fatalf("NewHanzodStore: %v", err)
	}
	defer store.Close()

	now := time.Now().UTC()
	wl := lease.WriterLease{
		Key:       "/hanzo/ha/s3/master",
		Node:      "s3-0",
		Addr:      "s3-0.s3-headless.hanzo.svc:9333",
		Epoch:     1,
		TTLSec:    30,
		ExpiresAt: now.Add(30 * time.Second),
		UpdatedAt: now,
	}
	ok, rec, err := store.Create(context.Background(), wl.Key, wl)
	if err != nil || !ok || !rec.Exists || rec.ModRev != 1 {
		t.Fatalf("Create failed: ok=%v rec=%+v err=%v", ok, rec, err)
	}
	wl.Epoch = 2
	ok, rec2, err := store.CompareAndSwap(context.Background(), wl.Key, rec.ModRev, wl)
	if err != nil || !ok || rec2.ModRev != 2 || rec2.Lease.Epoch != 2 {
		t.Fatalf("CAS failed: ok=%v rec2=%+v err=%v", ok, rec2, err)
	}
	// QuasarStateStore Load + Commit over Pure-PQ ZAP
	stKey := "/hanzo/ha/s3/master/state"
	st := QuasarMasterState{Epoch: 2, Writer: "s3-0", MaxFileID: 100}
	ok, srec, err := store.Commit(context.Background(), stKey, 0, st)
	if err != nil || !ok || srec.ModRev != 3 {
		t.Fatalf("Commit create failed: ok=%v srec=%+v err=%v", ok, srec, err)
	}
	loaded, err := store.Load(context.Background(), stKey)
	if err != nil || !loaded.Exists || loaded.State.MaxFileID != 100 || loaded.ModRev != 3 {
		t.Fatalf("Load failed: loaded=%+v err=%v", loaded, err)
	}
}

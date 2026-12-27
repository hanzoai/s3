// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package s3api_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"google.golang.org/protobuf/proto"
	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/filerstub"
	"hanzo.ai/s3/s3/s3api"
	filersvc "hanzo.ai/s3/s3/svc/filer"
	"hanzo.ai/s3/s3/svc/object"
	util_http "hanzo.ai/s3/s3/util/http"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
)

// memVolumeServer is an in-process HTTP volume server backing both :9000 and :18901.
type memVolumeServer struct {
	srv    *httptest.Server
	addr   string
	mu     sync.RWMutex
	chunks map[string][]byte
	nextID atomic.Uint64
}

func newMemVolumeServer(tb testing.TB) *memVolumeServer {
	tb.Helper()
	v := &memVolumeServer{chunks: make(map[string][]byte)}
	v.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fid := strings.TrimPrefix(r.URL.Path, "/")
		switch r.Method {
		case http.MethodPost, http.MethodPut:
			var data []byte
			var err error
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
				mr, mrErr := r.MultipartReader()
				if mrErr != nil {
					http.Error(w, mrErr.Error(), http.StatusBadRequest)
					return
				}
				part, pErr := mr.NextPart()
				if pErr != nil {
					http.Error(w, pErr.Error(), http.StatusBadRequest)
					return
				}
				data, err = io.ReadAll(part)
			} else {
				data, err = io.ReadAll(r.Body)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := md5.Sum(data)
			etag := hex.EncodeToString(sum[:])
			v.mu.Lock()
			v.chunks[fid] = append([]byte(nil), data...)
			v.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"`+etag+`"`)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"size":%d,"eTag":%q}`, len(data), etag)

		case http.MethodGet, http.MethodHead:
			v.mu.RLock()
			data, ok := v.chunks[fid]
			v.mu.RUnlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			start, end := 0, len(data)-1
			status := http.StatusOK
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
				if len(parts) == 2 {
					if s, err := strconv.Atoi(parts[0]); err == nil && s >= 0 && s < len(data) {
						start = s
						if parts[1] != "" {
							if e, err := strconv.Atoi(parts[1]); err == nil && e >= start {
								if e >= len(data) {
									e = len(data) - 1
								}
								end = e
							}
						}
						status = http.StatusPartialContent
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
					}
				}
			}
			slice := data[start : end+1]
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			w.WriteHeader(status)
			if r.Method == http.MethodGet {
				_, _ = w.Write(slice)
			}

		case http.MethodDelete:
			v.mu.Lock()
			data, ok := v.chunks[fid]
			delete(v.chunks, fid)
			v.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprintf(w, `{"size":%d}`, len(data))

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	v.addr = strings.TrimPrefix(v.srv.URL, "http://")
	tb.Cleanup(v.srv.Close)
	return v
}

func (v *memVolumeServer) allocFid() string {
	id := v.nextID.Add(1)
	return fmt.Sprintf("1,%08x%08x", id, id^0x5a5a5a5a)
}

// memFilerServer implements filer_pb.HanzoFilerServer over ZAP so both the real
// s3api.S3ApiServer (:9000) and object.FilerStore (:18901) share one live filer.
type memFilerServer struct {
	filerstub.FilerServer
	vol     *memVolumeServer
	mu      sync.RWMutex
	entries map[string]*filer_pb.Entry
}

func newMemFilerServer(vol *memVolumeServer) *memFilerServer {
	now := time.Now().Unix()
	f := &memFilerServer{
		vol:     vol,
		entries: make(map[string]*filer_pb.Entry),
	}
	f.entries["/buckets"] = &filer_pb.Entry{
		Name:        "buckets",
		IsDirectory: true,
		Attributes:  &filer_pb.FuseAttributes{Crtime: now, Mtime: now, FileMode: uint32(os.ModeDir | 0755)},
	}
	return f
}

func cleanFilerPath(dir, name string) string {
	d := strings.TrimRight(dir, "/")
	if d == "" {
		return "/" + name
	}
	return d + "/" + name
}

func (f *memFilerServer) ensureParentsLocked(dir string) {
	dir = strings.TrimRight(dir, "/")
	if dir == "" || dir == "/" {
		return
	}
	if _, ok := f.entries[dir]; ok {
		return
	}
	f.ensureParentsLocked(path.Dir(dir))
	now := time.Now().Unix()
	f.entries[dir] = &filer_pb.Entry{
		Name:        path.Base(dir),
		IsDirectory: true,
		Attributes:  &filer_pb.FuseAttributes{Crtime: now, Mtime: now, FileMode: uint32(os.ModeDir | 0755)},
	}
}

func (f *memFilerServer) GetFilerConfiguration(_ context.Context, _ *filer_pb.GetFilerConfigurationRequest) (*filer_pb.GetFilerConfigurationResponse, error) {
	return &filer_pb.GetFilerConfigurationResponse{DirBuckets: "/buckets"}, nil
}

func (f *memFilerServer) LookupDirectoryEntry(_ context.Context, req *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	e, ok := f.entries[cleanFilerPath(req.Directory, req.Name)]
	if !ok {
		return nil, filer_pb.ErrNotFound
	}
	return &filer_pb.LookupDirectoryEntryResponse{Entry: proto.Clone(e).(*filer_pb.Entry)}, nil
}

func (f *memFilerServer) CreateEntry(_ context.Context, req *filer_pb.CreateEntryRequest) (*filer_pb.CreateEntryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureParentsLocked(req.Directory)
	full := cleanFilerPath(req.Directory, req.Entry.Name)
	f.entries[full] = proto.Clone(req.Entry).(*filer_pb.Entry)
	return &filer_pb.CreateEntryResponse{}, nil
}

func (f *memFilerServer) UpdateEntry(_ context.Context, req *filer_pb.UpdateEntryRequest) (*filer_pb.UpdateEntryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	full := cleanFilerPath(req.Directory, req.Entry.Name)
	f.entries[full] = proto.Clone(req.Entry).(*filer_pb.Entry)
	return &filer_pb.UpdateEntryResponse{}, nil
}

func (f *memFilerServer) DeleteEntry(_ context.Context, req *filer_pb.DeleteEntryRequest) (*filer_pb.DeleteEntryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	full := cleanFilerPath(req.Directory, req.Name)
	e, ok := f.entries[full]
	if !ok {
		return &filer_pb.DeleteEntryResponse{}, nil
	}
	toDel := []string{full}
	if req.IsRecursive && e.IsDirectory {
		prefix := full + "/"
		for p := range f.entries {
			if strings.HasPrefix(p, prefix) {
				toDel = append(toDel, p)
			}
		}
	}
	for _, p := range toDel {
		if entry := f.entries[p]; entry != nil && req.IsDeleteData {
			for _, ch := range entry.GetChunks() {
				f.vol.mu.Lock()
				delete(f.vol.chunks, ch.GetFileIdString())
				f.vol.mu.Unlock()
			}
		}
		delete(f.entries, p)
	}
	return &filer_pb.DeleteEntryResponse{}, nil
}

func (f *memFilerServer) ListEntries(req *filer_pb.ListEntriesRequest, stream filer_pb.HanzoFiler_ListEntriesServer) error {
	f.mu.RLock()
	dir := strings.TrimRight(req.Directory, "/")
	var matched []*filer_pb.Entry
	for p, e := range f.entries {
		if path.Dir(p) != dir || p == dir {
			continue
		}
		if req.Prefix != "" && !strings.HasPrefix(e.Name, req.Prefix) {
			continue
		}
		if req.StartFromFileName != "" {
			if req.InclusiveStartFrom {
				if e.Name < req.StartFromFileName {
					continue
				}
			} else if e.Name <= req.StartFromFileName {
				continue
			}
		}
		matched = append(matched, proto.Clone(e).(*filer_pb.Entry))
	}
	f.mu.RUnlock()

	sort.Slice(matched, func(i, j int) bool { return matched[i].Name < matched[j].Name })
	if req.Limit > 0 && len(matched) > int(req.Limit) {
		matched = matched[:req.Limit]
	}
	for _, e := range matched {
		if err := stream.Send(&filer_pb.ListEntriesResponse{Entry: e}); err != nil {
			return err
		}
	}
	return nil
}

func (f *memFilerServer) AssignVolume(_ context.Context, _ *filer_pb.AssignVolumeRequest) (*filer_pb.AssignVolumeResponse, error) {
	return &filer_pb.AssignVolumeResponse{
		FileId: f.vol.allocFid(),
		Count:  1,
		Location: &filer_pb.Location{
			Url:       f.vol.addr,
			PublicUrl: f.vol.addr,
		},
	}, nil
}

func (f *memFilerServer) LookupVolume(_ context.Context, req *filer_pb.LookupVolumeRequest) (*filer_pb.LookupVolumeResponse, error) {
	m := make(map[string]*filer_pb.Locations, len(req.VolumeIds))
	for _, vid := range req.VolumeIds {
		m[vid] = &filer_pb.Locations{
			Locations: []*filer_pb.Location{{Url: f.vol.addr, PublicUrl: f.vol.addr}},
		}
	}
	return &filer_pb.LookupVolumeResponse{LocationsMap: m}, nil
}

func (f *memFilerServer) DistributedLock(_ context.Context, req *filer_pb.LockRequest) (*filer_pb.LockResponse, error) {
	return &filer_pb.LockResponse{RenewToken: "tok-" + req.Name, LockHostMovedTo: ""}, nil
}

func (f *memFilerServer) DistributedUnlock(_ context.Context, _ *filer_pb.UnlockRequest) (*filer_pb.UnlockResponse, error) {
	return &filer_pb.UnlockResponse{}, nil
}

func (f *memFilerServer) SubscribeMetadata(_ *filer_pb.SubscribeMetadataRequest, stream filer_pb.HanzoFiler_SubscribeMetadataServer) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (f *memFilerServer) SubscribeLocalMetadata(_ *filer_pb.SubscribeMetadataRequest, stream filer_pb.HanzoFiler_SubscribeLocalMetadataServer) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

type s3apiZAPAuth struct {
	s3a *s3api.S3ApiServer
}

func (a s3apiZAPAuth) Authorize(ctx context.Context, creds object.Credentials, action, bucket, key string) error {
	return a.s3a.AuthorizeCredentials(ctx, creds.AccessKey, creds.SecretKey, creds.SessionToken, action, bucket, key)
}

func (a s3apiZAPAuth) CanListBucket(ctx context.Context, creds object.Credentials, bucket string) bool {
	return a.s3a.CanListBucketCredentials(ctx, creds.AccessKey, creds.SecretKey, creds.SessionToken, bucket)
}

type dualStackEnv struct {
	httpSrv      *httptest.Server
	zapPQSrv     *transport.Server
	zapPlainSrv  *transport.Server
	s3a          *s3api.S3ApiServer
	vol          *memVolumeServer
	filer        *memFilerServer
	clientPQCert tls.Certificate
	caPool       *x509.CertPool
}

func mintDualStackMLDSA65PKI(tb testing.TB) (srvCert, cliCert tls.Certificate, pool *x509.CertPool) {
	tb.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		tb.Fatalf("mldsa CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-dual-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		tb.Fatalf("create CA: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)

	mint := func(serial int64, cn string, eku x509.ExtKeyUsage) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			tb.Fatalf("mldsa leaf: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost", cn},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			tb.Fatalf("create leaf: %v", err)
		}
		leaf, _ := x509.ParseCertificate(der)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
	}

	pool = x509.NewCertPool()
	pool.AddCert(caCert)
	return mint(2, "s3.hanzo.svc", x509.ExtKeyUsageServerAuth),
		mint(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth),
		pool
}

func startDualStackEnv(tb testing.TB, iamConfigJSON string) *dualStackEnv {
	tb.Helper()
	tb.Setenv("AWS_ACCESS_KEY_ID", "")
	tb.Setenv("AWS_SECRET_ACCESS_KEY", "")
	if util_http.GetGlobalHttpClient() == nil {
		util_http.InitGlobalHttpClient()
	}

	srvCert, cliCert, pool := mintDualStackMLDSA65PKI(tb)
	filerSrvTLS := &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	filerCliTLS := &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pool,
		ServerName:   "s3.hanzo.svc",
	}
	filerDialOpt := pb.DialOption{TLS: filerCliTLS}

	vol := newMemVolumeServer(tb)
	filerImpl := newMemFilerServer(vol)
	filerSrv, err := transport.ListenStreamPurePQ("tcp", "127.0.0.1:0", filerSrvTLS,
		filerwire.Dispatch(filersvc.NewServerBackend(filerImpl)),
		filerstream.Handler(filersvc.NewStreamServer(filerImpl)))
	if err != nil {
		tb.Fatalf("listen filer ZAP: %v", err)
	}
	tb.Cleanup(func() { _ = filerSrv.Close() })
	filerPort := filerSrv.Addr().(*net.TCPAddr).Port
	filerAddr := pb.ServerAddress(fmt.Sprintf("127.0.0.1:8888.%d", filerPort))

	cfgPath := ""
	if iamConfigJSON != "" {
		cfgPath = filepath.Join(tb.TempDir(), "s3_iam.json")
		if err := os.WriteFile(cfgPath, []byte(iamConfigJSON), 0600); err != nil {
			tb.Fatalf("write IAM config: %v", err)
		}
	}

	router := mux.NewRouter().SkipClean(true)
	s3a, err := s3api.NewS3ApiServerWithStore(router, &s3api.S3ApiServerOption{
		Filers:         []pb.ServerAddress{filerAddr},
		GrpcDialOption: filerDialOpt,
		BucketsPath:    "/buckets",
		Config:         cfgPath,
		AllowedOrigins: []string{"*"},
	}, "memory")
	if err != nil {
		tb.Fatalf("NewS3ApiServer: %v", err)
	}
	tb.Cleanup(s3a.Shutdown)

	httpSrv := httptest.NewServer(router)
	tb.Cleanup(httpSrv.Close)

	zapStore := object.NewFilerStoreWithOptions(object.FilerStoreOptions{
		Filers:      []pb.ServerAddress{filerAddr},
		DialOption:  filerDialOpt,
		BucketsPath: "/buckets",
		FilerClient: s3a.FilerClient(),
		ReaderCache: s3a.ReaderCache(),
		LockClient:  s3a.LockClient(),
		MinPartSize: 5 * 1024 * 1024,
	})
	auth := s3apiZAPAuth{s3a: s3a}

	zapPQSrv, err := object.ServePurePQ("tcp", "127.0.0.1:0", zapStore, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
	}, object.WithAuthorizer(auth))
	if err != nil {
		tb.Fatalf("ServePurePQ: %v", err)
	}
	tb.Cleanup(func() { _ = zapPQSrv.Close() })

	zapPlainSrv, err := object.Serve("tcp", "127.0.0.1:0", zapStore, object.WithAuthorizer(auth))
	if err != nil {
		tb.Fatalf("Serve plain: %v", err)
	}
	tb.Cleanup(func() { _ = zapPlainSrv.Close() })

	return &dualStackEnv{
		httpSrv:      httpSrv,
		zapPQSrv:     zapPQSrv,
		zapPlainSrv:  zapPlainSrv,
		s3a:          s3a,
		vol:          vol,
		filer:        filerImpl,
		clientPQCert: cliCert,
		caPool:       pool,
	}
}

func (e *dualStackEnv) dialPurePQ(tb testing.TB, opts ...object.ClientOption) *object.Client {
	tb.Helper()
	cli, err := object.DialPurePQ("tcp", e.zapPQSrv.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{e.clientPQCert},
		RootCAs:      e.caPool,
		ServerName:   "s3.hanzo.svc",
	}, opts...)
	if err != nil {
		tb.Fatalf("DialPurePQ: %v", err)
	}
	tb.Cleanup(func() { _ = cli.Close() })
	return cli
}

func makePatternBytes(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((i*73 + int(seed)*19 + i>>10) & 0xff)
	}
	return b
}

// TestZAP_HTTP_CrossCompatibility_MultiChunk_AndRange proves 100% byte-for-byte
// interoperability between HTTP S3 (:9000) and Pure-PQ mTLS ZAP (:18901):
//   - 9 MiB multi-chunk object PUT via HTTP :9000 -> GET + Range via ZAP :18901
//   - 9 MiB multi-chunk object PUT via ZAP :18901 -> GET + Range via HTTP :9000
//   - 5 MiB + 1 KiB MultipartUpload via ZAP :18901 -> GET + Range via HTTP :9000
func TestZAP_HTTP_CrossCompatibility_MultiChunk_AndRange(t *testing.T) {
	env := startDualStackEnv(t, "")
	zapCli := env.dialPurePQ(t)
	httpCli := env.httpSrv.Client()

	if err := zapCli.VerifyPurePQ(); err != nil {
		t.Fatalf("VerifyPurePQ: %v", err)
	}
	if err := zapCli.MakeBucket("cross", "us-east-1"); err != nil {
		t.Fatalf("MakeBucket: %v", err)
	}

	// --- Direction 1: HTTP :9000 PUT (9 MiB = 2 x 8 MiB chunks) -> Pure-PQ ZAP :18901 GET + Range ---
	const nineMiB = 9*1024*1024 + 321
	httpPayload := makePatternBytes(nineMiB, 11)
	putReq, _ := http.NewRequest(http.MethodPut, env.httpSrv.URL+"/cross/from-http/model.bin", bytes.NewReader(httpPayload))
	putReq.Header.Set("Content-Type", "application/x-model")
	putReq.Header.Set("Cache-Control", "max-age=600")
	putReq.Header.Set("X-Amz-Meta-Origin", "http-9000")
	putResp, err := httpCli.Do(putReq)
	if err != nil {
		t.Fatalf("HTTP PUT 9 MiB: %v", err)
	}
	_, _ = io.Copy(io.Discard, putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP PUT status = %d, want 200", putResp.StatusCode)
	}
	httpETag := strings.Trim(putResp.Header.Get("ETag"), `"`)

	// Verify ZAP StatObject + full GetObject + cross-chunk Range across the 8 MiB chunk boundary!
	st, err := zapCli.StatObject("cross", "from-http/model.bin")
	if err != nil {
		t.Fatalf("ZAP StatObject: %v", err)
	}
	if st.Size != nineMiB || st.ETag != httpETag || st.ContentType != "application/x-model" ||
		st.CacheControl != "max-age=600" || st.Metadata["origin"] != "http-9000" {
		t.Fatalf("ZAP StatObject mismatch: %+v (httpETag=%q)", st, httpETag)
	}
	zapGot, err := zapCli.GetObjectWithOptions("cross", "from-http/model.bin", object.GetOptions{})
	if err != nil {
		t.Fatalf("ZAP GetObject 9 MiB: %v", err)
	}
	if !bytes.Equal(zapGot.Data, httpPayload) || zapGot.ETag != httpETag {
		t.Fatalf("ZAP GetObject 9 MiB mismatch: len=%d etag=%q", len(zapGot.Data), zapGot.ETag)
	}

	const boundaryStart = 8*1024*1024 - 1024
	const boundaryEnd = 8*1024*1024 + 1023
	zapRange, err := zapCli.GetObjectWithOptions("cross", "from-http/model.bin", object.GetOptions{
		HasRange:   true,
		RangeStart: boundaryStart,
		RangeEnd:   boundaryEnd,
	})
	if err != nil {
		t.Fatalf("ZAP Range across 8 MiB boundary: %v", err)
	}
	if !zapRange.IsPartial || !bytes.Equal(zapRange.Data, httpPayload[boundaryStart:boundaryEnd+1]) {
		t.Fatalf("ZAP Range mismatch: partial=%v len=%d", zapRange.IsPartial, len(zapRange.Data))
	}

	// --- Direction 2: Pure-PQ ZAP :18901 PUT (9 MiB = 2 chunks) -> HTTP :9000 HEAD + GET + Range ---
	zapPayload := makePatternBytes(nineMiB, 23)
	putRes, err := zapCli.PutObjectWithOptions("cross", "from-zap/blob.bin", zapPayload, object.PutOptions{
		ContentType:  "application/octet-stream",
		CacheControl: "public, immutable",
		Metadata:     map[string]string{"origin": "zap-18901"},
	})
	if err != nil {
		t.Fatalf("ZAP PutObject 9 MiB: %v", err)
	}

	getReq, _ := http.NewRequest(http.MethodGet, env.httpSrv.URL+"/cross/from-zap/blob.bin", nil)
	getResp, err := httpCli.Do(getReq)
	if err != nil {
		t.Fatalf("HTTP GET 9 MiB: %v", err)
	}
	gotHTTP, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP GET status = %d, want 200", getResp.StatusCode)
	}
	if !bytes.Equal(gotHTTP, zapPayload) ||
		strings.Trim(getResp.Header.Get("ETag"), `"`) != putRes.ETag ||
		getResp.Header.Get("Cache-Control") != "public, immutable" ||
		getResp.Header.Get("X-Amz-Meta-Origin") != "zap-18901" {
		t.Fatalf("HTTP GET mismatch: len=%d etag=%q cc=%q meta=%q",
			len(gotHTTP), getResp.Header.Get("ETag"), getResp.Header.Get("Cache-Control"), getResp.Header.Get("X-Amz-Meta-Origin"))
	}

	// HTTP Range read across the 8 MiB chunk boundary of the ZAP-written object!
	rngReq, _ := http.NewRequest(http.MethodGet, env.httpSrv.URL+"/cross/from-zap/blob.bin", nil)
	rngReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", boundaryStart, boundaryEnd))
	rngResp, err := httpCli.Do(rngReq)
	if err != nil {
		t.Fatalf("HTTP Range GET: %v", err)
	}
	gotRangeHTTP, _ := io.ReadAll(rngResp.Body)
	_ = rngResp.Body.Close()
	if rngResp.StatusCode != http.StatusPartialContent || !bytes.Equal(gotRangeHTTP, zapPayload[boundaryStart:boundaryEnd+1]) {
		t.Fatalf("HTTP Range GET mismatch: status=%d len=%d", rngResp.StatusCode, len(gotRangeHTTP))
	}

	// --- Direction 3: MultipartUpload (5 MiB + 1 KiB) via ZAP -> HTTP :9000 GET ---
	upID, err := zapCli.CreateMultipartUpload("cross", "from-zap/mp.bin", object.PutOptions{
		ContentType: "application/x-multipart",
		Metadata:    map[string]string{"mode": "zap-mp"},
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	part1 := makePatternBytes(5*1024*1024, 41)
	part2 := makePatternBytes(1024, 42)
	p1, err := zapCli.UploadPart("cross", "from-zap/mp.bin", upID, 1, part1)
	if err != nil {
		t.Fatalf("UploadPart 1: %v", err)
	}
	p2, err := zapCli.UploadPart("cross", "from-zap/mp.bin", upID, 2, part2)
	if err != nil {
		t.Fatalf("UploadPart 2: %v", err)
	}
	comp, err := zapCli.CompleteMultipartUpload("cross", "from-zap/mp.bin", upID, []object.CompletedPart{
		{PartNumber: 1, ETag: p1.ETag},
		{PartNumber: 2, ETag: p2.ETag},
	})
	if err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}

	mpResp, err := httpCli.Get(env.httpSrv.URL + "/cross/from-zap/mp.bin")
	if err != nil {
		t.Fatalf("HTTP GET multipart: %v", err)
	}
	mpGot, _ := io.ReadAll(mpResp.Body)
	_ = mpResp.Body.Close()
	wantMP := append(append([]byte{}, part1...), part2...)
	if mpResp.StatusCode != http.StatusOK || !bytes.Equal(mpGot, wantMP) ||
		strings.Trim(mpResp.Header.Get("ETag"), `"`) != comp.ETag ||
		mpResp.Header.Get("Content-Type") != "application/x-multipart" ||
		mpResp.Header.Get("X-Amz-Meta-Mode") != "zap-mp" {
		t.Fatalf("HTTP GET multipart mismatch: status=%d len=%d etag=%q want=%q",
			mpResp.StatusCode, len(mpGot), mpResp.Header.Get("ETag"), comp.ETag)
	}
}

// TestZAP_S3IAM_PerBucketAuthorizationParity proves that S3ApiServer's real
// IAM configuration enforces identical per-bucket AccessKey/SecretKey permissions
// over Pure-PQ mTLS ZAP (:18901).
func TestZAP_S3IAM_PerBucketAuthorizationParity(t *testing.T) {
	const iamConfig = `{
  "identities": [
    {
      "name": "admin",
      "credentials": [{"accessKey": "AK_ADMIN", "secretKey": "SK_ADMIN"}],
      "actions": ["Admin", "Read", "Write", "List", "DeleteBucket"]
    },
    {
      "name": "tenant-a",
      "credentials": [{"accessKey": "AK_TENANT_A", "secretKey": "SK_TENANT_A"}],
      "actions": ["Read:bucket-a", "Write:bucket-a", "List:bucket-a"]
    },
    {
      "name": "readonly-a",
      "credentials": [{"accessKey": "AK_READ_A", "secretKey": "SK_READ_A"}],
      "actions": ["Read:bucket-a"]
    }
  ]
}`
	env := startDualStackEnv(t, iamConfig)

	admin := env.dialPurePQ(t, object.WithCredentials("AK_ADMIN", "SK_ADMIN"))
	tenantA := env.dialPurePQ(t, object.WithCredentials("AK_TENANT_A", "SK_TENANT_A"))
	readA := env.dialPurePQ(t, object.WithCredentials("AK_READ_A", "SK_READ_A"))
	badKey := env.dialPurePQ(t, object.WithCredentials("AK_ADMIN", "WRONG_SECRET"))
	anon := env.dialPurePQ(t)

	if err := admin.MakeBucket("bucket-a", ""); err != nil {
		t.Fatalf("admin MakeBucket(bucket-a): %v", err)
	}
	if err := admin.MakeBucket("bucket-b", ""); err != nil {
		t.Fatalf("admin MakeBucket(bucket-b): %v", err)
	}

	// Unauthenticated and wrong-secret callers are denied.
	if _, err := anon.ListBuckets(); !errors.Is(err, object.ErrAccessDenied) {
		t.Fatalf("anon ListBuckets = %v, want ErrAccessDenied", err)
	}
	if _, err := badKey.PutObject("bucket-a", "x", []byte("1"), "text/plain"); !errors.Is(err, object.ErrAccessDenied) {
		t.Fatalf("badKey PutObject = %v, want ErrAccessDenied", err)
	}

	// tenant-a can write/read/list bucket-a, denied on bucket-b, and ListBuckets filters to bucket-a only.
	if _, err := tenantA.PutObject("bucket-a", "doc.txt", []byte("hello-a"), "text/plain"); err != nil {
		t.Fatalf("tenantA PutObject(bucket-a): %v", err)
	}
	if _, err := tenantA.PutObject("bucket-b", "doc.txt", []byte("no"), "text/plain"); !errors.Is(err, object.ErrAccessDenied) {
		t.Fatalf("tenantA PutObject(bucket-b) = %v, want ErrAccessDenied", err)
	}
	if _, _, _, err := tenantA.GetObject("bucket-b", "doc.txt"); !errors.Is(err, object.ErrAccessDenied) {
		t.Fatalf("tenantA GetObject(bucket-b) = %v, want ErrAccessDenied", err)
	}
	bks, err := tenantA.ListBuckets()
	if err != nil || len(bks) != 1 || bks[0].Name != "bucket-a" {
		t.Fatalf("tenantA ListBuckets = %+v, err=%v, want [bucket-a]", bks, err)
	}

	// readonly-a can read bucket-a, denied on write/delete.
	got, _, _, err := readA.GetObject("bucket-a", "doc.txt")
	if err != nil || string(got) != "hello-a" {
		t.Fatalf("readA GetObject = (%q, %v)", got, err)
	}
	if _, err := readA.PutObject("bucket-a", "doc2.txt", []byte("nope"), "text/plain"); !errors.Is(err, object.ErrAccessDenied) {
		t.Fatalf("readA PutObject = %v, want ErrAccessDenied", err)
	}
	if _, err := readA.DeleteObject("bucket-a", "doc.txt"); !errors.Is(err, object.ErrAccessDenied) {
		t.Fatalf("readA DeleteObject = %v, want ErrAccessDenied", err)
	}
}

// --- Benchmarks: ZAP :18901 vs HTTP :9000 (64 KiB & 4 MiB) ---

func benchmarkPutObject(b *testing.B, size int) {
	env := startDualStackEnv(b, "")
	zapPQ := env.dialPurePQ(b)
	zapPlain, err := object.Dial("tcp", env.zapPlainSrv.Addr().String())
	if err != nil {
		b.Fatalf("Dial plain: %v", err)
	}
	b.Cleanup(func() { _ = zapPlain.Close() })
	httpCli := env.httpSrv.Client()

	if err := zapPQ.MakeBucket("bench", ""); err != nil {
		b.Fatalf("MakeBucket: %v", err)
	}
	payload := makePatternBytes(size, 77)

	b.Run("HTTP_9000", func(b *testing.B) {
		b.SetBytes(int64(size))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			req, _ := http.NewRequest(http.MethodPut, env.httpSrv.URL+"/bench/http-put.bin", bytes.NewReader(payload))
			req.ContentLength = int64(size)
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := httpCli.Do(req)
			if err != nil {
				b.Fatalf("HTTP PUT: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				b.Fatalf("HTTP PUT status %d", resp.StatusCode)
			}
		}
	})

	b.Run("ZAP_18901_Plain", func(b *testing.B) {
		b.SetBytes(int64(size))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := zapPlain.PutObject("bench", "zap-plain-put.bin", payload, "application/octet-stream"); err != nil {
				b.Fatalf("ZAP plain PUT: %v", err)
			}
		}
	})

	b.Run("ZAP_18901_PurePQ_mTLS", func(b *testing.B) {
		b.SetBytes(int64(size))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := zapPQ.PutObject("bench", "zap-pq-put.bin", payload, "application/octet-stream"); err != nil {
				b.Fatalf("ZAP Pure-PQ PUT: %v", err)
			}
		}
	})
}

func benchmarkGetObject(b *testing.B, size int) {
	env := startDualStackEnv(b, "")
	zapPQ := env.dialPurePQ(b)
	zapPlain, err := object.Dial("tcp", env.zapPlainSrv.Addr().String())
	if err != nil {
		b.Fatalf("Dial plain: %v", err)
	}
	b.Cleanup(func() { _ = zapPlain.Close() })
	httpCli := env.httpSrv.Client()

	if err := zapPQ.MakeBucket("bench", ""); err != nil {
		b.Fatalf("MakeBucket: %v", err)
	}
	payload := makePatternBytes(size, 88)
	if _, err := zapPQ.PutObject("bench", "get-obj.bin", payload, "application/octet-stream"); err != nil {
		b.Fatalf("seed PutObject: %v", err)
	}

	b.Run("HTTP_9000", func(b *testing.B) {
		b.SetBytes(int64(size))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, err := httpCli.Get(env.httpSrv.URL + "/bench/get-obj.bin")
			if err != nil {
				b.Fatalf("HTTP GET: %v", err)
			}
			n, _ := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || n != int64(size) {
				b.Fatalf("HTTP GET status=%d n=%d", resp.StatusCode, n)
			}
		}
	})

	b.Run("ZAP_18901_Plain", func(b *testing.B) {
		b.SetBytes(int64(size))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, _, _, err := zapPlain.GetObject("bench", "get-obj.bin")
			if err != nil || len(got) != size {
				b.Fatalf("ZAP plain GET err=%v len=%d", err, len(got))
			}
		}
	})

	b.Run("ZAP_18901_PurePQ_mTLS", func(b *testing.B) {
		b.SetBytes(int64(size))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, _, _, err := zapPQ.GetObject("bench", "get-obj.bin")
			if err != nil || len(got) != size {
				b.Fatalf("ZAP Pure-PQ GET err=%v len=%d", err, len(got))
			}
		}
	})
}

func BenchmarkZAPvsHTTP_PutObject_64KiB(b *testing.B) { benchmarkPutObject(b, 64*1024) }
func BenchmarkZAPvsHTTP_GetObject_64KiB(b *testing.B) { benchmarkGetObject(b, 64*1024) }
func BenchmarkZAPvsHTTP_PutObject_4MiB(b *testing.B)  { benchmarkPutObject(b, 4*1024*1024) }
func BenchmarkZAPvsHTTP_GetObject_4MiB(b *testing.B)  { benchmarkGetObject(b, 4*1024*1024) }

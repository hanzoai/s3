package s3server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/operation"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	masterzap "hanzo.ai/s3/s3/svc/master"
	"hanzo.ai/s3/s3/util"
	masterwire "hanzo.ai/s3/s3/wire/master"
	masterstream "hanzo.ai/s3/s3/wire/master/masterstream"
)

// assigningMaster hands out one volume after another, on the servers listed.
type assigningMaster struct {
	master_pb.UnimplementedHanzoServer
	servers []string
	next    atomic.Int32
}

func (m *assigningMaster) KeepConnected(stream master_pb.Hanzo_KeepConnectedServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&master_pb.KeepConnectedResponse{VolumeLocation: &master_pb.VolumeLocation{}}); err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); err != nil {
			return err
		}
	}
}

func (m *assigningMaster) Assign(context.Context, *master_pb.AssignRequest) (*master_pb.AssignResponse, error) {
	n := int(m.next.Add(1))
	server := m.servers[min(n, len(m.servers))-1]
	return &master_pb.AssignResponse{
		Fid: strconv.Itoa(n) + ",01637037d6", Count: 1,
		Location: &master_pb.Location{Url: server, PublicUrl: server},
	}, nil
}

// An assignment reaches the filer as a whole upload address with the file id in
// it. A server that did not answer is not sent to again under another one.
func TestFilerDoesNotReturnToASilentServer(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for one upload deadline")
	}
	release := make(chan struct{})
	var sent atomic.Int32
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		io.Copy(io.Discard, r.Body)
		<-release
	}))
	defer silent.Close()
	defer close(release)
	answering := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"size":1}`)
	}))
	defer answering.Close()
	at := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

	// two volumes on the silent server, then one that answers
	master := &assigningMaster{servers: []string{at(silent), at(silent), at(answering)}}
	pki := mintServerTestMLDSA65PKI(t, "filer.hanzo.test")
	v := util.GetViper()
	for _, key := range []string{"grpc.ca", "grpc.master.cert", "grpc.master.key", "grpc.filer.cert", "grpc.filer.key", "grpc.client.cert", "grpc.client.key"} {
		was := v.GetString(key)
		t.Cleanup(func() { v.Set(key, was) })
	}
	v.Set("grpc.ca", pki.caPath)
	for _, component := range []string{"grpc.master", "grpc.filer", "grpc.client"} {
		v.Set(component+".cert", pki.certPath)
		v.Set(component+".key", pki.keyPath)
	}
	listener, _, err := pb.ListenStreamZap("127.0.0.1:0", "grpc.master",
		masterwire.Dispatch(masterzap.NewServerBackend(master)),
		masterstream.Handler(masterzap.NewStreamServer(master)))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	zapPort := listener.Addr().(*net.TCPAddr).Port
	address := pb.NewServerAddress("127.0.0.1", 1, pb.GrpcPortFromZapPort(zapPort))

	f := filer.NewFiler(*pb.NewServiceDiscoveryFromMap(map[string]pb.ServerAddress{"m": address}),
		pb.DialOption{}, "127.0.0.1:1", "", "", "", "", 255, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.MasterClient.KeepConnectedToMaster(ctx)

	fs := &FilerServer{option: &FilerOption{}, filer: f}
	chunks, err := fs.dataToChunkWithSSE(ctx, httptest.NewRequest(http.MethodPut, "/f", nil),
		"f", "text/plain", []byte("x"), 0, &operation.StorageOption{})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 || !strings.HasPrefix(chunks[0].GetFileIdString(), "3,") {
		t.Fatalf("chunks = %v, want the third volume", chunks)
	}
	if n := sent.Load(); n != 1 {
		t.Fatalf("%d uploads sent to the silent server, want 1", n)
	}
}

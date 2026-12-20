package filer

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/filerstub"
	"hanzo.ai/s3/s3/pb/master_pb"
	filersvc "hanzo.ai/s3/s3/svc/filer"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
	"zap-proto.io/go/transport"
)

// The wait doubles from peerRetryBase to peerRetryCap, stays within the
// jitter band and never exceeds the cap however many attempts have failed.
func TestPeerRetryDelay_GrowsAndCaps(t *testing.T) {
	within := func(got, nominal time.Duration) bool {
		return got >= nominal*3/4 && got <= nominal*5/4
	}
	nominal := peerRetryBase
	for failures := 1; failures <= 64; failures++ {
		want := nominal
		if want > peerRetryCap {
			want = peerRetryCap
		}
		for i := 0; i < 50; i++ {
			if got := peerRetryDelay(failures); !within(got, want) {
				t.Fatalf("failures=%d: delay %v outside the jitter band of %v", failures, got, want)
			}
		}
		nominal *= 2
		if nominal > peerRetryCap {
			nominal = peerRetryCap
		}
	}
	if peerRetryDelay(1) >= peerRetryDelay(8) {
		t.Fatal("delay did not grow with consecutive failures")
	}
}

// A loop whose peer is unreachable spends its time waiting between attempts.
// Removing the peer during that wait must end the loop at once instead of
// after the wait and one more attempt.
func TestLoopSubscribeToOneFiler_StopsDuringWait(t *testing.T) {
	ma := NewMetaAggregator(nil, "127.0.0.1:1.2", pb.DialOption{})
	defer ma.MetaLogBuffer.ShutdownLogBuffer()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ma.loopSubscribeToOneFiler(nil, "127.0.0.1:1.2", "127.0.0.1:1.2", time.Now(), stop)
	}()

	time.Sleep(500 * time.Millisecond) // the first attempt was refused; the loop is waiting
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("loop kept waiting after its peer was removed")
	}
}

type fakePeerFilerServer struct {
	filerstub.FilerServer
	signature int32

	mu       sync.Mutex
	epochs   []int32
	active   int
	subStart chan int32
	subEnd   chan int32
}

func (s *fakePeerFilerServer) GetFilerConfiguration(_ context.Context, _ *filer_pb.GetFilerConfigurationRequest) (*filer_pb.GetFilerConfigurationResponse, error) {
	return &filer_pb.GetFilerConfigurationResponse{Signature: s.signature}, nil
}

func (s *fakePeerFilerServer) TraverseBfsMetadata(_ *filer_pb.TraverseBfsMetadataRequest, _ filer_pb.HanzoFiler_TraverseBfsMetadataServer) error {
	return nil
}

func (s *fakePeerFilerServer) SubscribeLocalMetadata(req *filer_pb.SubscribeMetadataRequest, stream filer_pb.HanzoFiler_SubscribeLocalMetadataServer) error {
	s.mu.Lock()
	s.epochs = append(s.epochs, req.ClientEpoch)
	s.active++
	s.mu.Unlock()
	s.subStart <- req.ClientEpoch

	<-stream.Context().Done()

	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	s.subEnd <- req.ClientEpoch
	return stream.Context().Err()
}

// OnPeerUpdate must cancel an active peer subscription immediately when a peer
// is re-announced or dropped, and each reconnect must get a strictly higher
// ClientEpoch with zero abandoned server-side readers.
func TestOnPeerUpdate_CancelsActiveSubscriptionAndAdvancesEpoch(t *testing.T) {
	srvTLS := installMetaAggPurePQTestPKI(t)
	peerSrv := &fakePeerFilerServer{
		signature: 777,
		subStart:  make(chan int32, 8),
		subEnd:    make(chan int32, 8),
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := transport.ServeStream(transport.WrapPurePQListener(rawLn, srvTLS),
		filerwire.Dispatch(filersvc.NewServerBackend(peerSrv)),
		filerstream.Handler(filersvc.NewStreamServer(peerSrv)),
	)
	defer srv.Close()

	_, portStr, err := net.SplitHostPort(rawLn.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	grpcPort, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("Atoi: %v", err)
	}
	peerAddr := pb.NewServerAddressWithGrpcPort("127.0.0.1:1", grpcPort)

	f, _ := newTestFilerWithStubStore()
	f.Signature = 777 // same signature avoids offset/bootstrap I/O while exercising full SubscribeLocalMetadata stream lifecycle
	f.UniqueFilerId = 42
	ma := NewMetaAggregator(f, "127.0.0.1:9999.19999", pb.DialOption{})
	defer ma.MetaLogBuffer.ShutdownLogBuffer()

	// 1. Add peer -> first subscription starts.
	ma.OnPeerUpdate(&master_pb.ClusterNodeUpdate{Address: string(peerAddr), IsAdd: true}, time.Now())
	var epoch1 int32
	select {
	case epoch1 = <-peerSrv.subStart:
	case <-time.After(3 * time.Second):
		t.Fatal("first peer subscription did not connect")
	}

	// 2. Re-announce peer -> previous active stream must cancel promptly and new epoch must be higher.
	ma.OnPeerUpdate(&master_pb.ClusterNodeUpdate{Address: string(peerAddr), IsAdd: true}, time.Now())
	var epoch2 int32
	select {
	case epoch2 = <-peerSrv.subStart:
	case <-time.After(3 * time.Second):
		t.Fatal("second peer subscription did not connect")
	}
	if epoch2 <= epoch1 {
		t.Fatalf("expected strictly increasing ClientEpoch on re-announce: epoch1=%d epoch2=%d", epoch1, epoch2)
	}
	select {
	case ended := <-peerSrv.subEnd:
		if ended != epoch1 {
			t.Fatalf("expected first stream epoch %d to cancel, got %d", epoch1, ended)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replaced active peer stream was not cancelled — abandoned reader leak")
	}

	// 3. Remove peer -> second active stream must cancel immediately with zero active readers remaining.
	ma.OnPeerUpdate(&master_pb.ClusterNodeUpdate{Address: string(peerAddr), IsAdd: false}, time.Now())
	select {
	case ended := <-peerSrv.subEnd:
		if ended != epoch2 {
			t.Fatalf("expected second stream epoch %d to cancel, got %d", epoch2, ended)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("removed active peer stream was not cancelled — abandoned reader leak")
	}

	peerSrv.mu.Lock()
	remaining := peerSrv.active
	peerSrv.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 active server readers after peer removal, got %d", remaining)
	}
}

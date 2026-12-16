package filer

import (
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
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

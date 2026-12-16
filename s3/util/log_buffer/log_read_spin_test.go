package log_buffer

import (
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb/filer_pb"
)

// A client that reconnects under the same reader name leaves two concurrent
// LoopProcessLogData calls on one buffer. When the first one leaves, the
// second must go on waiting for data at the health-check cadence instead of
// spinning on a notification channel the first one tore down.
func TestLoopProcessLogData_SameNameReaderLeavingDoesNotSpinTheOther(t *testing.T) {
	logBuffer := NewLogBuffer("spin", time.Minute, func(*LogBuffer, time.Time, time.Time, []byte, int64, int64) {}, nil, nil)
	defer logBuffer.ShutdownLogBuffer()

	eachEntry := func(*filer_pb.LogEntry) (bool, error) { return false, nil }
	start := NewMessagePosition(time.Now().UnixNano(), -2)

	var staysCalls atomic.Int64
	var staysDone atomic.Bool
	stays := make(chan struct{})
	go func() {
		defer close(stays)
		logBuffer.LoopProcessLogData("same-name", start, 0, func() bool {
			staysCalls.Add(1)
			return !staysDone.Load()
		}, eachEntry)
	}()

	var leaverLeave atomic.Bool
	leaves := make(chan struct{})
	go func() {
		defer close(leaves)
		logBuffer.LoopProcessLogData("same-name", start, 0, func() bool {
			return !leaverLeave.Load()
		}, eachEntry)
	}()

	time.Sleep(100 * time.Millisecond) // both readers are registered and waiting
	leaverLeave.Store(true)
	// The leaver notices at its next wake-up (one health-check interval) and exits.
	select {
	case <-leaves:
	case <-time.After(2 * notificationHealthCheckInterval):
		t.Fatal("reader did not leave")
	}

	before := staysCalls.Load()
	time.Sleep(time.Second)
	spins := staysCalls.Load() - before

	staysDone.Store(true)
	select {
	case <-stays:
	case <-time.After(2 * notificationHealthCheckInterval):
		t.Fatal("remaining reader did not exit")
	}

	// One wake-up per notificationHealthCheckInterval, i.e. about 4 in a second.
	if spins > 20 {
		t.Fatalf("remaining reader woke %d times in 1s, want at most 20: it is spinning", spins)
	}
}

// Each registration owns its channel: writes notify every live subscriber,
// and a subscriber that left neither receives nor sees its channel closed.
func TestRegisterSubscriber_PrivateChannels(t *testing.T) {
	logBuffer := NewLogBuffer("private", time.Minute, func(*LogBuffer, time.Time, time.Time, []byte, int64, int64) {}, nil, nil)
	defer logBuffer.ShutdownLogBuffer()

	first := logBuffer.RegisterSubscriber()
	second := logBuffer.RegisterSubscriber()
	third := logBuffer.RegisterSubscriber()
	logBuffer.UnregisterSubscriber(first)

	if err := logBuffer.AddDataToBuffer([]byte("k"), []byte("v"), time.Now().UnixNano()); err != nil {
		t.Fatalf("AddDataToBuffer: %v", err)
	}

	for name, ch := range map[string]chan struct{}{"second": second, "third": third} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("%s subscriber was not notified", name)
		}
	}
	select {
	case <-first:
		t.Fatal("unregistered subscriber's channel is closed or was notified")
	default:
	}
}

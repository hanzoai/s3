package s3server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"hanzo.ai/ha/kine"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	s3topo "hanzo.ai/s3/s3/topology"
)

// countingKV counts what is asked of the lease store, and holds every question
// while it is told to.
type countingKV struct {
	*fakeKineKVClient
	asked atomic.Int64
	held  atomic.Pointer[chan struct{}]
}

func (k *countingKV) Get(ctx context.Context, key string, o ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	k.asked.Add(1)
	if gate := k.held.Load(); gate != nil {
		select {
		case <-*gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return k.fakeKineKVClient.Get(ctx, key, o...)
}

func (k *countingKV) hold() (release func()) {
	gate := make(chan struct{})
	k.held.Store(&gate)
	return func() { k.held.Store(nil); close(gate) }
}

// oneWriter is a master alone, holding the lease, and the time it lives by.
func oneWriter(t *testing.T) (*QuasarCoordinator, *countingKV, *atomic.Int64) {
	t.Helper()
	kv := &countingKV{fakeKineKVClient: newFakeKineKVClient()}
	late := new(atomic.Int64)
	topo := newQuasarTestTopology()
	c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:      topo,
		Self:      "127.0.0.1:9333",
		Peers:     []pb.ServerAddress{"127.0.0.1:9333"},
		Endpoints: []string{"127.0.0.1:2379"},
		KineDial:  func([]string, time.Duration) (kine.KVClient, error) { return kv, nil },
		LeaseTTL:  15 * time.Second,
		Now:       func() time.Time { return time.Now().Add(time.Duration(late.Load())) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Stop)
	topo.Coordinator = c
	if _, err := c.Reconcile(context.Background()); err != nil || !c.IsWriter() {
		t.Fatalf("writer=%t err=%v", c.IsWriter(), err)
	}
	return c, kv, late
}

// An upload does not wait for the lease store: a run is asked for once.
func TestFileIDsAreHandedOutWithoutAskingTheStore(t *testing.T) {
	c, kv, _ := oneWriter(t)
	first, err := c.NextFileId(1)
	if err != nil {
		t.Fatal(err)
	}
	before := kv.asked.Load()
	for i := uint64(1); i < 10_000; i++ {
		if id, err := c.NextFileId(1); err != nil || id != first+i {
			t.Fatalf("id %d, err %v, want %d", id, err, first+i)
		}
	}
	if n := kv.asked.Load() - before; n != 0 {
		t.Fatalf("10000 file ids asked the store %d times", n)
	}
	// Past the end of the run the next one follows, and one larger than a run is whole.
	id, err := c.NextFileId(fileIDRun)
	if err != nil || id != first+fileIDRun {
		t.Fatalf("second run starts at %d, err %v, want %d", id, err, first+fileIDRun)
	}
	big, err := c.NextFileId(3 * fileIDRun)
	if err != nil || big != id+fileIDRun {
		t.Fatalf("a request larger than a run starts at %d, err %v, want %d", big, err, id+fileIDRun)
	}
}

// While the store gives errors, and while it gives no answer at all, the writer goes on
// until its lease runs out, and not a moment longer.
func TestAWriterOutlastsAStoreThatDoesNotAnswer(t *testing.T) {
	c, kv, late := oneWriter(t)
	last, err := c.NextFileId(1)
	if err != nil {
		t.Fatal(err)
	}
	epoch := c.FencingEpoch()
	kv.SetFailErr(errors.New("no answer"))
	for i := 0; i < 3; i++ {
		if _, err := c.Reconcile(context.Background()); !errors.Is(err, ErrQuasarQuorumLost) {
			t.Fatalf("reconcile: %v", err)
		}
		if _, _, err := c.AllocateVolumeId(1); !errors.Is(err, ErrQuasarQuorumLost) {
			t.Fatalf("a volume id needs the store: %v", err)
		}
		id, err := c.NextFileId(1)
		if err != nil || id != last+1 {
			t.Fatalf("file id %d, err %v, want %d", id, err, last+1)
		}
		last = id
	}
	kv.SetFailErr(nil)
	if _, err := c.Reconcile(context.Background()); err != nil || !c.IsWriter() || c.FencingEpoch() != epoch {
		t.Fatalf("writer=%t epoch=%d err=%v, want the same term to go on", c.IsWriter(), c.FencingEpoch(), err)
	}

	release := kv.hold()
	defer release()
	grown := make(chan error, 1)
	go func() { _, _, err := c.AllocateVolumeId(1); grown <- err }()
	for deadline := time.Now().Add(5 * time.Second); kv.asked.Load() == 0 || c.allocMu.TryLock(); {
		if time.Now().After(deadline) {
			t.Fatal("the volume id never asked")
		}
		c.allocMu.Unlock()
		time.Sleep(time.Millisecond)
	}
	began := time.Now()
	if id, err := c.NextFileId(1); err != nil || id != last+1 {
		t.Fatalf("file id %d, err %v, while a volume id waits", id, err)
	}
	if d := time.Since(began); d > time.Second {
		t.Fatalf("a file id waited %s for a volume id", d)
	}

	late.Store(int64(16 * time.Second))
	if _, err := c.NextFileId(1); !errors.Is(err, s3topo.ErrNotWriter) || c.IsWriter() {
		t.Fatalf("writer=%t err=%v after the lease ran out", c.IsWriter(), err)
	}
}

// A renewal that took place keeps the writer even if the shared record behind it
// could not be read.
func TestARenewedLeaseOutlastsAnUnreadRecord(t *testing.T) {
	c, _, late := oneWriter(t)
	was, _ := c.ActiveLease()
	c.stateStore = unreadStore{c.stateStore}
	late.Store(int64(8 * time.Second))
	if _, err := c.Reconcile(context.Background()); !errors.Is(err, ErrQuasarQuorumLost) {
		t.Fatalf("reconcile: %v", err)
	}
	now, ok := c.ActiveLease()
	if !ok || !now.ExpiresAt.After(was.ExpiresAt) || now.Epoch != was.Epoch {
		t.Fatalf("held=%t lease %+v, want the renewed one of epoch %d", ok, now, was.Epoch)
	}
}

type unreadStore struct{ QuasarStateStore }

func (unreadStore) Load(context.Context, string) (QuasarStateRecord, error) {
	return QuasarStateRecord{}, ErrQuasarQuorumLost
}

// Everybody who waits for the same run gets the same answer. Asking again for each of
// them would make the last one wait for all the others.
func TestWaitingForARunIsAnsweredOnce(t *testing.T) {
	c, kv, _ := oneWriter(t)
	release := kv.hold()
	before := kv.asked.Load()
	const callers = 50
	var wg sync.WaitGroup
	var failed atomic.Int64
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.NextFileId(1); errors.Is(err, ErrQuasarQuorumLost) {
				failed.Add(1)
			}
		}()
	}
	time.Sleep(100 * time.Millisecond) // all of them are waiting
	kv.SetFailErr(errors.New("no answer"))
	release()
	wg.Wait()
	if failed.Load() != callers {
		t.Fatalf("%d of %d were told", failed.Load(), callers)
	}
	if n := kv.asked.Load() - before; n > 8 {
		t.Fatalf("%d callers asked the store %d times", callers, n)
	}
	kv.SetFailErr(nil)
	if _, err := c.NextFileId(1); err != nil {
		t.Fatalf("after the store is back: %v", err)
	}
}

// An id somebody reports to be in use is not handed out, wherever it lies.
func TestAReportedFileIDIsNotHandedOut(t *testing.T) {
	c, _, _ := oneWriter(t)
	first, err := c.NextFileId(1)
	if err != nil {
		t.Fatal(err)
	}
	c.ObserveMaxFileId(first + 100)
	if id, err := c.NextFileId(1); err != nil || id != first+101 {
		t.Fatalf("id %d, err %v, want %d", id, err, first+101)
	}
	c.ObserveMaxFileId(first + 5*fileIDRun)
	if id, err := c.NextFileId(1); err != nil || id <= first+5*fileIDRun {
		t.Fatalf("id %d, err %v, want one past %d", id, err, first+5*fileIDRun)
	}
}

// Assign is how an upload gets its place. It must not ask the store either.
func TestAnAssignmentDoesNotAskTheStore(t *testing.T) {
	c, kv, late := oneWriter(t)
	ms := &MasterServer{
		option: &MasterOption{Master: "127.0.0.1:9333", DefaultReplicaPlacement: "000", VolumeGrowthDisabled: true},
		Topo:   c.topo,
	}
	if _, err := c.NextFileId(1); err != nil {
		t.Fatal(err)
	}
	kv.SetFailErr(errors.New("no answer"))
	before := kv.asked.Load()
	// This topology has no volume, which is as far as an assignment can come here.
	_, err := ms.Assign(context.Background(), &master_pb.AssignRequest{Count: 1, DataCenter: "none"})
	if errors.Is(err, s3topo.ErrNotWriter) || errors.Is(err, ErrQuasarQuorumLost) {
		t.Fatalf("assignment refused for the lease store: %v", err)
	}
	if n := kv.asked.Load() - before; n != 0 {
		t.Fatalf("an assignment asked the store %d times", n)
	}
	late.Store(int64(16 * time.Second))
	if _, err := ms.Assign(context.Background(), &master_pb.AssignRequest{Count: 1}); !errors.Is(err, s3topo.ErrNotWriter) {
		t.Fatalf("assignment after the lease ran out: %v", err)
	}
}

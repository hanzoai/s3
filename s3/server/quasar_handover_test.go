package s3server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"hanzo.ai/ha"
	"hanzo.ai/ha/kine"

	"hanzo.ai/s3/s3/pb"
)

// slowKV answers a read as a lease server on the network does, a moment later,
// so requests that do not wait for each other overlap.
type slowKV struct{ *fakeKineKVClient }

func (s slowKV) Get(ctx context.Context, key string, o ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	time.Sleep(time.Millisecond)
	return s.fakeKineKVClient.Get(ctx, key, o...)
}

// given records every file id handed out and fails on a repeat.
type given struct {
	mu   sync.Mutex
	seen map[uint64]bool
}

func (g *given) add(t *testing.T, id uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen[id] {
		t.Errorf("file id %d given twice", id)
	}
	g.seen[id] = true
}

// One writer, many requests at once and no other master: none may be refused.
// On 23 December 2026 the writer refused 91 of its own in 45 seconds.
func TestQuasarCoordinator_AWriterNeverFencesItself(t *testing.T) {
	fk := slowKV{newFakeKineKVClient()}
	topo := newQuasarTestTopology()
	c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
		Topo:          topo,
		Self:          "127.0.0.1:9333",
		Peers:         []pb.ServerAddress{"127.0.0.1:9333"},
		Endpoints:     []string{"127.0.0.1:2379"},
		KineDial:      func([]string, time.Duration) (kine.KVClient, error) { return fk, nil },
		LeaseTTL:      30 * time.Second,
		RenewInterval: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	topo.Coordinator = c
	if _, err := c.Reconcile(context.Background()); err != nil || !c.IsWriter() {
		t.Fatalf("writer=%t err=%v", c.IsWriter(), err)
	}

	ids := given{seen: map[uint64]bool{}}
	var wg sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				if _, err := c.AuthorizeProtectedMutation(context.Background()); err != nil {
					t.Errorf("authorize: %v", err)
					return
				}
				id, err := c.NextFileId(1)
				if err != nil {
					t.Errorf("file id: %v", err)
					return
				}
				ids.add(t, id)
			}
		}()
	}
	wg.Wait()
}

// The writer changes while both masters are taking writes. The old writer must
// refuse every write that starts after the new one holds the lease, the new
// writer must refuse none, and no file id may be handed out by both.
func TestQuasarCoordinator_WriterChangesDuringWrites(t *testing.T) {
	ctx := context.Background()
	fk := slowKV{newFakeKineKVClient()}
	_, auth := buildS3BFT4Authority(t)

	var offset atomic.Int64
	start := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	now := func() time.Time { return start.Add(time.Duration(offset.Load())) }
	var down atomic.Value
	down.Store("")

	peers := []pb.ServerAddress{"10.0.0.19:9333", "10.0.0.57:9333", "10.0.0.235:9333"}
	masters := make([]*QuasarCoordinator, len(peers))
	for i, self := range peers {
		topo := newQuasarTestTopology()
		c, err := NewQuasarCoordinator(QuasarCoordinatorConfig{
			Topo:        topo,
			Self:        self,
			Peers:       peers,
			Endpoints:   []string{"127.0.0.1:2379"},
			KineDial:    func([]string, time.Duration) (kine.KVClient, error) { return fk, nil },
			LeaseTTL:    10 * time.Second,
			Authority:   auth,
			ProbeHealth: func(_ context.Context, m ha.Member) bool { return m.ID != down.Load().(string) },
			Now:         now,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Stop()
		topo.Coordinator = c
		masters[i] = c
	}
	writer := func() (*QuasarCoordinator, pb.ServerAddress) {
		var found *QuasarCoordinator
		var addr pb.ServerAddress
		for i, c := range masters {
			if string(peers[i]) == down.Load().(string) {
				continue
			}
			if _, err := c.Reconcile(ctx); err != nil {
				t.Fatalf("reconcile %s: %v", peers[i], err)
			}
			if c.IsWriter() {
				if found != nil {
					t.Fatalf("two writers: %s and %s", addr, peers[i])
				}
				found, addr = c, peers[i]
			}
		}
		if found == nil {
			t.Fatal("no writer")
		}
		return found, addr
	}
	old, oldAddr := writer()
	oldEpoch := old.FencingEpoch()

	ids := given{seen: map[uint64]bool{}}
	var (
		wg       sync.WaitGroup
		changed  atomic.Bool
		done     atomic.Bool
		before   atomic.Int64
		refused  atomic.Int64
		accepted atomic.Int64
	)
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				late := changed.Load()
				_, err := old.AuthorizeProtectedMutation(ctx)
				var id uint64
				if err == nil {
					id, err = old.NextFileId(1)
				}
				switch {
				case err == nil && late:
					t.Error("the old writer accepted a write after the change")
					return
				case err == nil:
					ids.add(t, id)
					before.Add(1)
				case late:
					refused.Add(1)
					time.Sleep(time.Millisecond)
				}
			}
		}()
	}
	for deadline := time.Now().Add(20 * time.Second); before.Load() < 40; {
		if time.Now().After(deadline) {
			t.Fatal("the first writer accepted too few writes")
		}
		time.Sleep(time.Millisecond)
	}

	// The writer's host stops answering and its lease runs out, mid-write.
	down.Store(string(oldAddr))
	offset.Store(int64(11 * time.Second))
	next, nextAddr := writer()
	changed.Store(true)
	if next == old || next.FencingEpoch() <= oldEpoch {
		t.Fatalf("writer %s epoch %d did not follow %s epoch %d", nextAddr, next.FencingEpoch(), oldAddr, oldEpoch)
	}
	var nw sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		nw.Add(1)
		go func() {
			defer nw.Done()
			for i := 0; i < 8; i++ {
				epoch, err := next.AuthorizeProtectedMutation(ctx)
				if err != nil {
					t.Errorf("new writer refused a write: %v", err)
					return
				}
				if epoch != next.FencingEpoch() {
					t.Errorf("write under epoch %d, want %d", epoch, next.FencingEpoch())
				}
				id, err := next.NextFileId(1)
				if err != nil {
					t.Errorf("new writer file id: %v", err)
					return
				}
				ids.add(t, id)
				accepted.Add(1)
			}
		}()
	}
	nw.Wait()
	for deadline := time.Now().Add(20 * time.Second); refused.Load() < 8; {
		if time.Now().After(deadline) {
			t.Fatalf("the old writer refused only %d writes", refused.Load())
		}
		time.Sleep(time.Millisecond)
	}
	done.Store(true)
	wg.Wait()
	t.Logf("before %d, refused after %d, accepted by the new writer %d", before.Load(), refused.Load(), accepted.Load())
}

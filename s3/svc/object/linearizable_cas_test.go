// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/wdclient"
)

// replicaFiler wraps a fakeFilerClient with simulated server-side LockRing
// ObjectTransaction forwarding (matching s3/server/filer_grpc_server.go) and
// transport-failure injection so tests exercise exact multi-replica behavior.
type replicaFiler struct {
	addr         pb.ServerAddress
	inner        *fakeFilerClient
	peers        map[pb.ServerAddress]*replicaFiler
	lockClient   *cluster.LockClient
	unreachable  atomic.Bool
	lookupCalls  atomic.Int64
	txnCalls     atomic.Int64
	forwardCalls atomic.Int64
}

func (r *replicaFiler) forwardToOwner(ctx context.Context, in *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	if in.RouteKey != "" && !in.IsMoved && r.lockClient != nil {
		if owner := r.lockClient.PrimaryForKey(in.RouteKey); owner != "" && !owner.Equals(r.addr) {
			if peer := r.peers[owner]; peer != nil {
				r.forwardCalls.Add(1)
				forwarded := &filer_pb.ObjectTransactionRequest{
					LockKey:            in.LockKey,
					Condition:          in.Condition,
					Mutations:          in.Mutations,
					IsFromOtherCluster: in.IsFromOtherCluster,
					Signatures:         in.Signatures,
					ConditionKey:       in.ConditionKey,
					RouteKey:           in.RouteKey,
					IsMoved:            true,
				}
				return peer.ObjectTransaction(ctx, forwarded)
			}
		}
	}
	return r.inner.ObjectTransaction(ctx, in)
}

type replicaFilerClient struct {
	*fakeFilerClient
	r *replicaFiler
}

func (c *replicaFilerClient) LookupDirectoryEntry(ctx context.Context, in *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	c.r.lookupCalls.Add(1)
	return c.fakeFilerClient.LookupDirectoryEntry(ctx, in)
}

func (c *replicaFilerClient) ObjectTransaction(ctx context.Context, in *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	c.r.txnCalls.Add(1)
	return c.r.forwardToOwner(ctx, in)
}

func (r *replicaFiler) ObjectTransaction(ctx context.Context, in *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	return r.forwardToOwner(ctx, in)
}

func (r *replicaFiler) client() filer_pb.HanzoFilerClient {
	return &replicaFilerClient{fakeFilerClient: r.inner, r: r}
}

func seedInlineEntry(fc *fakeFilerClient, bucket, key string, body []byte) string {
	sum := md5.Sum(body)
	etag := hex.EncodeToString(sum[:])
	now := time.Now().Unix()
	full := "/buckets/" + bucket + "/" + key
	dir, name := full[:bytes.LastIndexByte([]byte(full), '/')], full[bytes.LastIndexByte([]byte(full), '/')+1:]
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.ensureParentDirsLocked(dir)
	fc.entries[full] = &filer_pb.Entry{
		Name: name,
		Attributes: &filer_pb.FuseAttributes{
			Crtime:   now,
			Mtime:    now,
			FileMode: defaultFileMode,
			Mime:     "application/json",
			FileSize: uint64(len(body)),
			Md5:      sum[:],
		},
		Content:  append([]byte(nil), body...),
		Extended: map[string][]byte{s3_constants.ExtETagKey: []byte(etag)},
	}
	return etag
}

// buildReplicaCluster constructs 3 independent S3/Filer pods (s3-0, s3-1, s3-2)
// with separate local metadata stores (no async replication between them) and a
// shared LockRing, faithfully simulating zt://s3 load-balancing across replicas.
func buildReplicaCluster(t *testing.T, vol *fakeVolumeServer) (
	addrs []pb.ServerAddress,
	replicas map[pb.ServerAddress]*replicaFiler,
	stores map[pb.ServerAddress]*FilerStore,
	ring *cluster.LockClient,
) {
	t.Helper()
	addrs = []pb.ServerAddress{
		"s3-0.s3-headless.hanzo.svc:8888.18888",
		"s3-1.s3-headless.hanzo.svc:8888.18888",
		"s3-2.s3-headless.hanzo.svc:8888.18888",
	}
	ring = cluster.NewLockClient(pb.DialOption{}, addrs[0])
	ring.SetRing(addrs, 1)

	replicas = make(map[pb.ServerAddress]*replicaFiler, len(addrs))
	for _, a := range addrs {
		fc := newFakeFilerClient(vol)
		// Ensure the /buckets/org-db bucket exists on every replica.
		fc.mu.Lock()
		fc.ensureParentDirsLocked("/buckets/org-db")
		fc.mu.Unlock()
		replicas[a] = &replicaFiler{
			addr:       a,
			inner:      fc,
			peers:      replicas,
			lockClient: ring,
		}
	}

	stores = make(map[pb.ServerAddress]*FilerStore, len(addrs))
	for i, selfAddr := range addrs {
		// Each pod's FilerClient starts with itself as currentFiler (colocated
		// locality), followed by the other replicas.
		podFilers := make([]pb.ServerAddress, 0, len(addrs))
		podFilers = append(podFilers, selfAddr)
		for j, other := range addrs {
			if j != i {
				podFilers = append(podFilers, other)
			}
		}
		fc := wdclient.NewFilerClient(podFilers, pb.DialOption{}, "")
		store := NewFilerStoreWithOptions(FilerStoreOptions{
			Filers:         podFilers,
			FilerClient:    fc,
			LockClient:     ring,
			SmallFileLimit: 4096,
			LookupFileIdFn: func(_ context.Context, fid string) ([]string, error) {
				return []string{"http://" + vol.addr + "/" + fid}, nil
			},
		})
		store.withFilerAddrFn = func(addr pb.ServerAddress, _ bool, fn func(filer_pb.HanzoFilerClient) error) error {
			rep := replicas[addr]
			if rep == nil {
				return fmt.Errorf("unknown filer %s", addr)
			}
			if rep.unreachable.Load() {
				return fmt.Errorf("dial %s: connection refused", addr)
			}
			return fn(rep.client())
		}
		stores[selfAddr] = store
	}
	return addrs, replicas, stores, ring
}

// TestFilerStore_SplitReplicaStaleReadAndPutIfVersion reproduces the exact
// production bug:
//   - A client connects over zt://s3 load-balanced across s3-0, s3-1, s3-2.
//   - Non-owner replica s3-2 holds a stale local zapdb entry (v1) while the
//     LockRing owner (e.g. s3-0) holds the authoritative version (v2).
//   - Previously, Get/Stat on s3-2 read stale v1 locally while conditional Put
//     (PutIfVersion / If-Match) forwarded to the owner (v2), causing an
//     infinite ErrPreconditionFailed (ErrConflict) loop on org-db/loops/*.
//
// With LockRing-owner routing for reads, writes, and deletes, every replica
// observes linearizable metadata and CAS loops across all 3 pods succeed with
// zero conflicts even when cross-filer async replication is completely paused.
func TestFilerStore_SplitReplicaStaleReadAndPutIfVersion(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()

	addrs, replicas, stores, ring := buildReplicaCluster(t, vol)
	ctx := context.Background()

	const bucket = "org-db"
	const key = "loops/cron"
	routeKey := "s3.object.write:/buckets/" + bucket + "/" + key
	ownerAddr := ring.PrimaryForKey(routeKey)
	if ownerAddr == "" {
		t.Fatal("LockRing returned empty owner")
	}

	var nonOwners []pb.ServerAddress
	for _, a := range addrs {
		if a != ownerAddr {
			nonOwners = append(nonOwners, a)
		}
	}
	stalePodAddr := nonOwners[0]
	otherPodAddr := nonOwners[1]

	// Seed stale v1 on BOTH non-owner replicas and authoritative v2 on owner.
	v1ETag := seedInlineEntry(replicas[stalePodAddr].inner, bucket, key, []byte(`{"cursor":1}`))
	_ = seedInlineEntry(replicas[otherPodAddr].inner, bucket, key, []byte(`{"cursor":1}`))
	v2ETag := seedInlineEntry(replicas[ownerAddr].inner, bucket, key, []byte(`{"cursor":2}`))
	if v1ETag == v2ETag {
		t.Fatal("v1 and v2 ETags must differ")
	}

	staleStore := stores[stalePodAddr]

	// 1. HeadObject (Stat) and GetObject (Get) hitting stale non-owner pod MUST
	// return v2 from the LockRing owner, NOT stale v1 from its local store.
	st, err := staleStore.Stat(ctx, bucket, key)
	if err != nil {
		t.Fatalf("Stat on non-owner: %v", err)
	}
	if st.ETag != v2ETag {
		t.Fatalf("Stat on non-owner returned stale ETag %q, want owner ETag %q (v1=%q)", st.ETag, v2ETag, v1ETag)
	}

	got, err := staleStore.Get(ctx, bucket, key, GetOptions{})
	if err != nil {
		t.Fatalf("Get on non-owner: %v", err)
	}
	if got.ETag != v2ETag || string(got.Data) != `{"cursor":2}` {
		t.Fatalf("Get on non-owner returned ETag=%q body=%q, want ETag=%q body={\"cursor\":2}", got.ETag, string(got.Data), v2ETag)
	}

	// 2. Conditional PutIfVersion (If-Match: v2) hitting stale non-owner pod MUST
	// succeed (previously checkWritePreconditions read stale local v1 and failed
	// with ErrPreconditionFailed before even reaching ObjectTransaction).
	v3Body := []byte(`{"cursor":3}`)
	putRes, err := staleStore.Put(ctx, bucket, key, v3Body, PutOptions{
		ContentType: "application/json",
		IfMatch:     got.ETag,
	})
	if err != nil {
		t.Fatalf("Put(IfMatch: v2) on non-owner failed: %v", err)
	}

	// Verify the write went directly to owner without a non-owner forward hop.
	if fwd := replicas[stalePodAddr].forwardCalls.Load(); fwd != 0 {
		t.Fatalf("expected direct owner routing with 0 forward hops, got %d", fwd)
	}

	// 3. Stale If-Match (v1 or v2) MUST be rejected with ErrPreconditionFailed.
	if _, err := staleStore.Put(ctx, bucket, key, []byte(`{"cursor":999}`), PutOptions{IfMatch: v1ETag}); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("Put(IfMatch: stale v1) err = %v, want ErrPreconditionFailed", err)
	}
	if _, err := staleStore.Put(ctx, bucket, key, []byte(`{"cursor":999}`), PutOptions{IfMatch: v2ETag}); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("Put(IfMatch: stale v2) err = %v, want ErrPreconditionFailed", err)
	}

	// 4. 50-round load-balanced Get -> PutIfVersion CAS loop alternating across
	// s3-0, s3-1, s3-2 with ZERO replication between replicas, mixing inline
	// (<=4 KiB) and chunked (>4 KiB) payloads.
	curETag := putRes.ETag
	for i := 4; i < 54; i++ {
		readPod := stores[addrs[i%len(addrs)]]
		writePod := stores[addrs[(i+1)%len(addrs)]]

		cur, err := readPod.Get(ctx, bucket, key, GetOptions{})
		if err != nil {
			t.Fatalf("round %d Get: %v", i, err)
		}
		if cur.ETag != curETag {
			t.Fatalf("round %d Get saw stale ETag %q, want %q", i, cur.ETag, curETag)
		}

		var payload []byte
		if i%5 == 0 {
			// Exercise chunked (>4 KiB) path + pre-upload precondition check.
			payload = bytes.Repeat([]byte(fmt.Sprintf("chunk-%03d-", i)), 600)
		} else {
			payload = []byte(fmt.Sprintf(`{"cursor":%d}`, i))
		}
		res, err := writePod.Put(ctx, bucket, key, payload, PutOptions{
			ContentType: "application/json",
			IfMatch:     cur.ETag,
		})
		if err != nil {
			t.Fatalf("round %d Put(IfMatch) failed: %v", i, err)
		}
		curETag = res.ETag
	}

	// 5. Unconditional Put on non-owner MUST also commit on owner so a subsequent
	// Get/PutIfVersion on another replica sees it immediately.
	uncondBody := []byte(`{"cursor":1000}`)
	uncondRes, err := stores[otherPodAddr].Put(ctx, bucket, key, uncondBody, PutOptions{ContentType: "application/json"})
	if err != nil {
		t.Fatalf("unconditional Put on non-owner: %v", err)
	}
	gotAfterUncond, err := staleStore.Get(ctx, bucket, key, GetOptions{})
	if err != nil || gotAfterUncond.ETag != uncondRes.ETag {
		t.Fatalf("Get after unconditional Put = (%q, %v), want ETag %q", gotAfterUncond.ETag, err, uncondRes.ETag)
	}

	// 6. Delete on non-owner MUST delete on owner so immediate Get returns
	// ErrNoSuchKey and Put(IfNoneMatch: "*") succeeds on any replica.
	deleted, err := stores[otherPodAddr].Delete(ctx, bucket, key)
	if err != nil || !deleted {
		t.Fatalf("Delete on non-owner = (%v, %v), want (true, nil)", deleted, err)
	}
	if _, err := staleStore.Get(ctx, bucket, key, GetOptions{}); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("Get after Delete err = %v, want ErrNoSuchKey", err)
	}
	if _, err := staleStore.Put(ctx, bucket, key, []byte(`{"reborn":true}`), PutOptions{IfNoneMatch: "*"}); err != nil {
		t.Fatalf("Put(IfNoneMatch: *) after Delete failed: %v", err)
	}
}

// TestFilerStore_RebalancePriorOwnerReadFallback verifies that during a LockRing
// rebalance cooling-off window, if the newly elected owner does not yet have
// the key replicated (ErrNotFound), Get/Stat falls back once to PriorOwnerForKey.
func TestFilerStore_RebalancePriorOwnerReadFallback(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()

	addrs, replicas, stores, ring := buildReplicaCluster(t, vol)
	ctx := context.Background()

	const bucket = "org-db"
	const key = "loops/rebalance"
	routeKey := "s3.object.write:/buckets/" + bucket + "/" + key
	oldOwner := ring.PrimaryForKey(routeKey)

	// Write only on oldOwner.
	wantETag := seedInlineEntry(replicas[oldOwner].inner, bucket, key, []byte(`{"phase":"pre-rebalance"}`))

	// Remove oldOwner from the ring (simulating a rebalance to remaining nodes).
	var remaining []pb.ServerAddress
	for _, a := range addrs {
		if a != oldOwner {
			remaining = append(remaining, a)
		}
	}
	ring.SetRing(remaining, 2)
	newOwner := ring.PrimaryForKey(routeKey)
	if newOwner == oldOwner {
		t.Fatalf("expected ownership to move off %s", oldOwner)
	}

	// Query from the non-owner remaining replica: newOwner returns ErrNotFound,
	// so FilerStore consults PriorOwnerForKey (oldOwner) and returns the object.
	readerAddr := remaining[0]
	if readerAddr == newOwner {
		readerAddr = remaining[1]
	}
	got, err := stores[readerAddr].Get(ctx, bucket, key, GetOptions{})
	if err != nil {
		t.Fatalf("Get during rebalance window failed: %v", err)
	}
	if got.ETag != wantETag || string(got.Data) != `{"phase":"pre-rebalance"}` {
		t.Fatalf("Get during rebalance = (%q, %q), want (%q, pre-rebalance)", got.ETag, string(got.Data), wantETag)
	}
}

// TestFilerStore_OwnerUnreachableFailoverAndNoStalePrecheckReject verifies:
//  1. Transport failure on the LockRing owner fails over to a healthy replica
//     and marks the owner temporarily unreachable.
//  2. A multi-filer pod whose LockRing has not yet arrived (empty ring) does
//     NOT falsely reject a chunked conditional Put based on a stale local replica
//     before ObjectTransaction forwards to the authoritative owner.
func TestFilerStore_OwnerUnreachableFailoverAndNoStalePrecheckReject(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()

	addrs, replicas, stores, ring := buildReplicaCluster(t, vol)
	ctx := context.Background()

	const bucket = "org-db"
	const key = "loops/failover"
	routeKey := "s3.object.write:/buckets/" + bucket + "/" + key
	ownerAddr := ring.PrimaryForKey(routeKey)

	var nonOwnerAddr pb.ServerAddress
	for _, a := range addrs {
		if a != ownerAddr {
			nonOwnerAddr = a
			break
		}
	}

	// 1. Owner unreachable -> Get fails over to healthy replica cleanly.
	fallbackETag := seedInlineEntry(replicas[nonOwnerAddr].inner, bucket, key, []byte(`{"from":"replica"}`))
	replicas[ownerAddr].unreachable.Store(true)

	got, err := stores[nonOwnerAddr].Get(ctx, bucket, key, GetOptions{})
	if err != nil {
		t.Fatalf("Get failover when owner unreachable failed: %v", err)
	}
	if got.ETag != fallbackETag {
		t.Fatalf("Get failover ETag = %q, want %q", got.ETag, fallbackETag)
	}
	if !stores[nonOwnerAddr].ownerRecentlyUnreachable(ownerAddr) {
		t.Fatalf("expected owner %s to be marked recently unreachable", ownerAddr)
	}

	// Restore owner and seed v2 on owner while nonOwner still has stale v1.
	replicas[ownerAddr].unreachable.Store(false)
	v2ETag := seedInlineEntry(replicas[ownerAddr].inner, bucket, key, []byte(`{"from":"owner-v2"}`))

	// 2. Pod with cold (empty) LockClient ring receives a chunked (>4 KiB)
	// conditional Put(IfMatch: v2). Its local replica has stale fallbackETag,
	// so checkWritePreconditions MUST NOT reject on the non-owner local read;
	// ObjectTransaction forwards via RouteKey to ownerAddr and commits cleanly.
	coldRing := cluster.NewLockClient(pb.DialOption{}, nonOwnerAddr) // ring not yet set
	podFilers := []pb.ServerAddress{nonOwnerAddr, ownerAddr}
	coldStore := NewFilerStoreWithOptions(FilerStoreOptions{
		Filers:         podFilers,
		FilerClient:    wdclient.NewFilerClient(podFilers, pb.DialOption{}, ""),
		LockClient:     coldRing,
		SmallFileLimit: 4096,
		LookupFileIdFn: func(_ context.Context, _ string) ([]string, error) {
			return []string{"http://" + vol.addr}, nil
		},
	})
	coldStore.withFilerAddrFn = func(addr pb.ServerAddress, _ bool, fn func(filer_pb.HanzoFilerClient) error) error {
		return fn(replicas[addr].client())
	}

	bigV3 := bytes.Repeat([]byte("A"), 8*1024) // >4 KiB triggers chunk upload + pre-check
	res, err := coldStore.Put(ctx, bucket, key, bigV3, PutOptions{IfMatch: v2ETag})
	if err != nil {
		t.Fatalf("chunked Put(IfMatch: v2) on cold-ring pod failed: %v", err)
	}
	if res.Size != int64(len(bigV3)) {
		t.Fatalf("unexpected size %d, want %d", res.Size, len(bigV3))
	}

	// Verify concurrent CAS stress across all 3 pods under -race.
	var wg sync.WaitGroup
	var winners, conflicts atomic.Int32
	start := make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			pod := stores[addrs[id%len(addrs)]]
			_, putErr := pod.Put(ctx, bucket, key, []byte(fmt.Sprintf(`{"winner":%d}`, id)), PutOptions{
				IfMatch: res.ETag,
			})
			switch {
			case putErr == nil:
				winners.Add(1)
			case errors.Is(putErr, ErrPreconditionFailed):
				conflicts.Add(1)
			default:
				t.Errorf("worker %d unexpected err: %v", id, putErr)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if winners.Load() != 1 || conflicts.Load() != 11 {
		t.Fatalf("cross-pod CAS race: winners=%d conflicts=%d, want 1/11", winners.Load(), conflicts.Load())
	}
}

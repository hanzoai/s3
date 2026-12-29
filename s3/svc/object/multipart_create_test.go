// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"testing"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	objectwire "hanzo.ai/s3/s3/wire/object"
)

// Run two independent S3 endpoints against a three-filer ring. No metadata
// replication: both writes must reach the same owner to exclude a collision.
func TestMultipartCreateOnlyPurePQ(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	addrs, replicas, stores, ring := buildReplicaCluster(t, vol)
	const bucket, key = "org-db", "repos/archive"
	owner := ring.PrimaryForKey(stores[addrs[0]].objectRouteKey(bucket, key))
	if owner == "" {
		t.Fatal("no owner")
	}
	serverCert, clientCert, roots := mintMLDSA65PKI(t, "s3.purepq.hanzo.test", "cloud.purepq.hanzo.test")
	type contender struct {
		client  *Client
		upload  string
		parts   []CompletedPart
		content []byte
		err     error
		result  PutResult
	}
	var racers []contender
	for i, addr := range addrs {
		if addr == owner {
			continue
		}
		srv, err := ServePurePQ("tcp", "127.0.0.1:0", stores[addr], &tls.Config{Certificates: []tls.Certificate{serverCert}, ClientCAs: roots})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()
		cli, err := DialPurePQ("tcp", srv.Addr().String(), &tls.Config{Certificates: []tls.Certificate{clientCert}, RootCAs: roots, ServerName: "s3.purepq.hanzo.test"}, WithLanes(1))
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()
		if err := cli.VerifyPurePQ(); err != nil {
			t.Fatal(err)
		}
		id, err := cli.CreateMultipartUpload(bucket, key, PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r := contender{client: cli, upload: id}
		for n, data := range [][]byte{deterministicPayload(5<<20, byte(i)), []byte("tail")} {
			p, err := cli.UploadPart(bucket, key, id, uint32(n+1), data)
			if err != nil {
				t.Fatal(err)
			}
			r.parts = append(r.parts, CompletedPart{PartNumber: p.PartNumber, ETag: p.ETag})
			r.content = append(r.content, data...)
		}
		racers = append(racers, r)
	}
	if len(racers) != 2 {
		t.Fatalf("got %d clients", len(racers))
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range racers {
		r := &racers[i]
		wg.Go(func() {
			<-start
			r.result, r.err = r.client.CompleteMultipartUploadIfAbsent(bucket, key, r.upload, r.parts)
		})
	}
	close(start)
	wg.Wait()
	winner, loser := racers[0], racers[1]
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, ErrPreconditionFailed) || winner.result.Size != int64(len(winner.content)) {
		t.Fatalf("race: winner=%+v %v loser=%v", winner.result, winner.err, loser.err)
	}
	if replicas[owner].txnCalls.Load() != 2 {
		t.Fatalf("owner transactions: %d", replicas[owner].txnCalls.Load())
	}
	if err := loser.client.AbortMultipartUpload(bucket, key, loser.upload); err != nil {
		t.Fatal(err)
	}
	for _, r := range racers {
		data, _, _, err := r.client.GetObject(bucket, key)
		if err != nil || !bytes.Equal(data, winner.content) {
			t.Fatalf("after abort got %d bytes, err=%v", len(data), err)
		}
	}
}

func TestMultipartCreateOnlySingleFiler(t *testing.T) {
	cli, _, _, cleanup := newTestFilerStoreServer(t, 1<<20, -1, nil)
	defer cleanup()
	const bucket, key = "archive", "repo"
	if err := cli.MakeBucket(bucket, ""); err != nil {
		t.Fatal(err)
	}
	id, err := cli.CreateMultipartUpload(bucket, key, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	part, err := cli.UploadPart(bucket, key, id, 1, []byte("new archive"))
	if err != nil {
		t.Fatal(err)
	}
	// A competing single PUT wins after the parts have already been uploaded.
	if _, err := cli.PutObject(bucket, key, []byte("existing"), ""); err != nil {
		t.Fatal(err)
	}
	parts := []CompletedPart{{PartNumber: 1, ETag: part.ETag}}
	if _, err := cli.CompleteMultipartUploadIfAbsent(bucket, key, id, parts); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("collision: %v", err)
	}
	if err := cli.AbortMultipartUpload(bucket, key, id); err != nil {
		t.Fatal(err)
	}
	if got, _, _, err := cli.GetObject(bucket, key); err != nil || string(got) != "existing" {
		t.Fatalf("after collision: %q %v", got, err)
	}
}

func TestMultipartCreateOnlyUnsupportedStore(t *testing.T) {
	store := newMemStore()
	req := objectwire.NewCompleteMultipartUploadRequest(objectwire.CompleteMultipartUploadRequestInput{Bucket: "blobs", Key: "repo", UploadId: "id"})
	h := handler{store: store}
	if _, err := h.CompleteMultipartUploadIfAbsent(nil, req); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("unsupported store: %v", err)
	}
	h.auth = AuthorizerFunc(func(_ context.Context, _ Credentials, action, bucket, key string) error {
		if action != ActionWrite || bucket != "blobs" || key != "repo" {
			t.Errorf("wrong authorization %s %s %s", action, bucket, key)
		}
		return ErrAccessDenied
	})
	if _, err := h.CompleteMultipartUploadIfAbsent(nil, req); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("expected auth before checking capability, got %v", err)
	}
}

type noAckFiler struct{ *fakeFilerClient }

func (noAckFiler) ObjectTransaction(context.Context, *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	return nil, nil
}

func TestMultipartCreateOnlyRequiresTransaction(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	fc := newFakeFilerClient(vol)
	store := NewFilerStoreWithOptions(FilerStoreOptions{WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error { return fn(noAckFiler{fc}) }})
	ctx := t.Context()
	const bucket, key = "archive", "repo"
	if err := store.MakeBucket(ctx, bucket, ""); err != nil {
		t.Fatal(err)
	}
	id, err := store.CreateMultipartUpload(ctx, bucket, key, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	part, err := store.UploadPart(ctx, bucket, key, id, 1, []byte("new archive"))
	if err != nil {
		t.Fatal(err)
	}
	parts := []CompletedPart{{PartNumber: 1, ETag: part.ETag}}
	if _, err := store.CompleteMultipartUploadIfAbsent(ctx, bucket, key, id, parts); !errors.Is(err, errObjectTxnApplication) {
		t.Fatalf("missing acknowledgement: %v", err)
	}
	store.filers = []pb.ServerAddress{"one:8888", "two:8888"}
	if _, err := store.CompleteMultipartUploadIfAbsent(ctx, bucket, key, id, parts); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("missing owner: %v", err)
	}
	if _, err := store.Stat(ctx, bucket, key); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("unexpected publication: %v", err)
	}
}

// Chunk publication can exceed the 64 MiB transport frame without assembling
// the object in a single request or response.
func TestMultipartCreateOnlyBeyondSingleFrame(t *testing.T) {
	if testing.Short() {
		t.Skip("large multipart upload")
	}
	const partSize = 8 << 20
	const bucket, key = "archive", "large.git"
	cli, _, _, cleanup := newTestFilerStoreServer(t, partSize, defaultMinPartSize, nil)
	defer cleanup()
	if err := cli.MakeBucket(bucket, ""); err != nil {
		t.Fatal(err)
	}
	id, err := cli.CreateMultipartUpload(bucket, key, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data := deterministicPayload(partSize, 7)
	var parts []CompletedPart
	for i := 1; i <= 9; i++ {
		chunk := data
		if i == 9 {
			chunk = []byte("tail")
		}
		p, err := cli.UploadPart(bucket, key, id, uint32(i), chunk)
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, CompletedPart{PartNumber: p.PartNumber, ETag: p.ETag})
	}
	res, err := cli.CompleteMultipartUploadIfAbsent(bucket, key, id, parts)
	if err != nil || res.Size != 8*partSize+4 {
		t.Fatalf("complete: %+v %v", res, err)
	}
	got, err := cli.GetObjectWithOptions(bucket, key, GetOptions{HasRange: true, RangeStart: 8*partSize - 4, RangeEnd: 8*partSize + 3, IfMatch: res.ETag})
	if err != nil || !bytes.Equal(got.Data, append(data[partSize-4:], "tail"...)) {
		t.Fatalf("tail: %x %v", got.Data, err)
	}
}

// Simulate a response lost after the authority has already linked the chunks.
type lostAckFiler struct{ *fakeFilerClient }

func (f lostAckFiler) ObjectTransaction(ctx context.Context, req *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	resp, err := f.fakeFilerClient.ObjectTransaction(ctx, req)
	if err == nil && resp.ErrorCode == filer_pb.FilerError_OK && req.Mutations[len(req.Mutations)-1].Type == filer_pb.ObjectMutation_PUT {
		return nil, context.DeadlineExceeded
	}
	return resp, err
}

func TestMultipartCreateOnlyLostAck(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	fc := newFakeFilerClient(vol)
	store := NewFilerStoreWithOptions(FilerStoreOptions{WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error { return fn(lostAckFiler{fc}) }})
	ctx := t.Context()
	const bucket, key = "archive", "repo"
	if err := store.MakeBucket(ctx, bucket, ""); err != nil {
		t.Fatal(err)
	}
	id, err := store.CreateMultipartUpload(ctx, bucket, key, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	content := deterministicPayload(1<<16, 42)
	part, err := store.UploadPart(ctx, bucket, key, id, 1, content)
	if err != nil {
		t.Fatal(err)
	}
	parts := []CompletedPart{{PartNumber: 1, ETag: part.ETag}}
	if _, err = store.CompleteMultipartUploadIfAbsent(ctx, bucket, key, id, parts); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost ack: %v", err)
	}
	if _, err = store.CompleteMultipartUploadIfAbsent(ctx, bucket, key, id, parts); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("retry after lost ack: %v", err)
	}
	if err = store.AbortMultipartUpload(ctx, bucket, key, id); err != nil && !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("abort: %v", err)
	}
	got, err := store.Get(ctx, bucket, key, GetOptions{})
	if err != nil || !bytes.Equal(got.Data, content) {
		t.Fatalf("abort damaged published bytes: size %d, err %v", len(got.Data), err)
	}
}

func TestMultipartCreateOnlyHandoff(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	addrs, replicas, stores, ring := buildReplicaCluster(t, vol)
	const bucket, key = "org-db", "repo"
	ctx := t.Context()
	route := stores[addrs[0]].objectRouteKey(bucket, key)
	prior := ring.PrimaryForKey(route)
	seedInlineEntry(replicas[prior].inner, bucket, key, []byte("original"))
	var remaining []pb.ServerAddress
	for _, addr := range addrs {
		if addr != prior {
			remaining = append(remaining, addr)
		}
	}
	ring.SetRing(remaining, 2)
	owner := ring.PrimaryForKey(route)
	store := stores[owner]
	id, err := store.CreateMultipartUpload(ctx, bucket, key, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	part, err := store.UploadPart(ctx, bucket, key, id, 1, []byte("other"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CompleteMultipartUploadIfAbsent(ctx, bucket, key, id, []CompletedPart{{PartNumber: 1, ETag: part.ETag}})
	if !errors.Is(err, ErrConditionalRequestConflict) {
		t.Fatalf("handoff must block publication, got %v", err)
	}
	if replicas[owner].txnCalls.Load() != 0 {
		t.Fatal("transaction reached the new owner")
	}
	got, err := store.Get(ctx, bucket, key, GetOptions{})
	if err != nil || string(got.Data) != "original" {
		t.Fatalf("original lost: %v", err)
	}
}

func TestMultipartCreateOnlyInterrupted(t *testing.T) {
	cli, _, _, cleanup := newTestFilerStoreServer(t, 1<<20, -1, nil)
	defer cleanup()
	const bucket, key = "archive", "repo"
	if err := cli.MakeBucket(bucket, ""); err != nil {
		t.Fatal(err)
	}
	id, err := cli.CreateMultipartUpload(bucket, key, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := cli.UploadPart(bucket, key, id, 1, []byte("partial"))
	if err != nil {
		t.Fatal(err)
	}
	parts := []CompletedPart{{PartNumber: 1, ETag: p.ETag}, {PartNumber: 2, ETag: "missing"}}
	if _, err := cli.CompleteMultipartUploadIfAbsent(bucket, key, id, parts); !errors.Is(err, ErrInvalidPart) {
		t.Fatalf("missing part: %v", err)
	}
	if _, _, _, err := cli.GetObject(bucket, key); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("visible before publish: %v", err)
	}
	if err := cli.AbortMultipartUpload(bucket, key, id); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CompleteMultipartUploadIfAbsent(bucket, key, id, parts[:1]); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("replayed abort: %v", err)
	}
	if _, _, _, err := cli.GetObject(bucket, key); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("aborted data visible: %v", err)
	}
}

// Drop the reply after deleting the losing upload. Another upload with the
// same destination may have won by the time the first caller retries.
type lostAbortAckFiler struct{ *fakeFilerClient }

func (f lostAbortAckFiler) ObjectTransaction(ctx context.Context, req *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	resp, err := f.fakeFilerClient.ObjectTransaction(ctx, req)
	if err == nil && resp.ErrorCode == filer_pb.FilerError_OK && req.Mutations[0].IsDeleteData {
		return nil, context.DeadlineExceeded
	}
	return resp, err
}

func TestMultipartCreateOnlyLostAbortAckDifferentIDs(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	fc := newFakeFilerClient(vol)
	store := NewFilerStoreWithOptions(FilerStoreOptions{WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error { return fn(lostAbortAckFiler{fc}) }})
	ctx := t.Context()
	const bucket, key = "archive", "repo"
	if err := store.MakeBucket(ctx, bucket, ""); err != nil {
		t.Fatal(err)
	}
	stage := func(data []byte) (string, []CompletedPart) {
		t.Helper()
		id, err := store.CreateMultipartUpload(ctx, bucket, key, PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		part, err := store.UploadPart(ctx, bucket, key, id, 1, data)
		if err != nil {
			t.Fatal(err)
		}
		return id, []CompletedPart{{PartNumber: 1, ETag: part.ETag}}
	}
	loser, first := stage(deterministicPayload(1<<16, 1))
	want := deterministicPayload(1<<16, 2)
	winner, second := stage(want)
	if loser == winner {
		t.Fatal("expected distinct upload IDs")
	}
	if err := store.AbortMultipartUpload(ctx, bucket, key, loser); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost abort ack: %v", err)
	}
	if _, err := store.CompleteMultipartUploadIfAbsent(ctx, bucket, key, winner, second); err != nil {
		t.Fatal(err)
	}
	if err := store.AbortMultipartUpload(ctx, bucket, key, loser); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("abort retry: %v", err)
	}
	if _, err := store.CompleteMultipartUploadIfAbsent(ctx, bucket, key, loser, first); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("completion retry: %v", err)
	}
	got, err := store.Get(ctx, bucket, key, GetOptions{})
	if err != nil || !bytes.Equal(got.Data, want) {
		t.Fatalf("winner lost: size %d, err %v", len(got.Data), err)
	}
}

// Run another gateway's abort after the publishing gateway has read every
// staging entry but before the owner's transaction acquires its path lock.
type abortBeforePublishFiler struct {
	*fakeFilerClient
	abort func() error
}

func (f abortBeforePublishFiler) ObjectTransaction(ctx context.Context, req *filer_pb.ObjectTransactionRequest) (*filer_pb.ObjectTransactionResponse, error) {
	if err := f.abort(); err != nil {
		return nil, err
	}
	return f.fakeFilerClient.ObjectTransaction(ctx, req)
}

func TestMultipartCreateOnlyConcurrentAbort(t *testing.T) {
	vol := newFakeVolumeServer(t)
	defer vol.close()
	fc := newFakeFilerClient(vol)
	gateway := func(client filer_pb.HanzoFilerClient) *FilerStore {
		return NewFilerStoreWithOptions(FilerStoreOptions{WithFilerClientFn: func(_ bool, fn func(filer_pb.HanzoFilerClient) error) error { return fn(client) }})
	}
	ctx := t.Context()
	const bucket, key = "archive", "repo"
	other := gateway(fc)
	if err := other.MakeBucket(ctx, bucket, ""); err != nil {
		t.Fatal(err)
	}
	id, err := other.CreateMultipartUpload(ctx, bucket, key, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	part, err := other.UploadPart(ctx, bucket, key, id, 1, deterministicPayload(1<<16, 17))
	if err != nil {
		t.Fatal(err)
	}
	aborted := false
	pub := gateway(abortBeforePublishFiler{fc, func() error {
		err := other.AbortMultipartUpload(ctx, bucket, key, id)
		aborted = err == nil
		return err
	}})
	parts := []CompletedPart{{PartNumber: 1, ETag: part.ETag}}
	if _, err := pub.CompleteMultipartUploadIfAbsent(ctx, bucket, key, id, parts); err == nil || !aborted {
		t.Fatalf("publication err %v, aborted %t", err, aborted)
	}
	if _, err := other.Get(ctx, bucket, key, GetOptions{}); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("aborted upload published: %v", err)
	}
}

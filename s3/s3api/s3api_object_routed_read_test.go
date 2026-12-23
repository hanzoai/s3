package s3api

import (
	"context"
	"testing"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/wdclient"
)

// A flagged owner reads back as recently unreachable; an unflagged one does not.
func TestOwnerRecentlyUnreachable(t *testing.T) {
	s3a := &S3ApiServer{}
	owner := pb.ServerAddress("127.0.0.1:8888.18888")

	if s3a.ownerRecentlyUnreachable(owner) {
		t.Fatal("unmarked owner should not be flagged")
	}
	s3a.markOwnerUnreachable(owner)
	if !s3a.ownerRecentlyUnreachable(owner) {
		t.Fatal("marked owner should be flagged within the TTL")
	}
	if s3a.ownerRecentlyUnreachable(pb.ServerAddress("127.0.0.1:9999.19999")) {
		t.Fatal("a different owner should not be flagged")
	}
}

type stubLookupFilerClient struct {
	filer_pb.HanzoFilerClient
	entries map[string]*filer_pb.Entry
}

func (c *stubLookupFilerClient) LookupDirectoryEntry(_ context.Context, req *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	full := req.Directory + "/" + req.Name
	e, ok := c.entries[full]
	if !ok {
		return &filer_pb.LookupDirectoryEntryResponse{}, nil
	}
	return &filer_pb.LookupDirectoryEntryResponse{Entry: e}, nil
}

// TestResolveObjectEntryRoutesToLockRingOwner verifies that HTTP conditional
// GET/HEAD (via resolveObjectEntry) reads from the key's LockRing write owner
// rather than a stale colocated replica.
func TestResolveObjectEntryRoutesToLockRingOwner(t *testing.T) {
	// Use two distinct local grpc ports backed by in-process local filer clients.
	ownerAddr := pb.ServerAddress("127.0.0.1:18811.28811")
	staleAddr := pb.ServerAddress("127.0.0.1:18812.28812")
	t.Cleanup(func() {
		pb.UnregisterLocalFilerClient(28811)
		pb.UnregisterLocalFilerClient(28812)
	})

	ring := cluster.NewLockClient(pb.DialOption{}, staleAddr)
	ring.SetRing([]pb.ServerAddress{ownerAddr, staleAddr}, 1)

	// Pick an object key owned by ownerAddr.
	const bucket = "org-db"
	var key string
	for i := 0; i < 64; i++ {
		cand := "loops/k-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		if ring.PrimaryForKey(objectWriteRouteKeyPrefix+"/buckets/"+bucket+"/"+cand) == ownerAddr {
			key = cand
			break
		}
	}
	if key == "" {
		t.Fatal("could not find a key owned by ownerAddr")
	}

	fullPath := "/buckets/" + bucket + "/" + key
	ownerStub := &stubLookupFilerClient{
		entries: map[string]*filer_pb.Entry{
			"/buckets/" + bucket: {Name: bucket, IsDirectory: true},
			fullPath:             {Name: key[len("loops/"):], Extended: map[string][]byte{s3_constants.ExtETagKey: []byte("fresh-owner-v2")}},
		},
	}
	staleStub := &stubLookupFilerClient{
		entries: map[string]*filer_pb.Entry{
			"/buckets/" + bucket: {Name: bucket, IsDirectory: true},
			fullPath:             {Name: key[len("loops/"):], Extended: map[string][]byte{s3_constants.ExtETagKey: []byte("stale-local-v1")}},
		},
	}
	pb.RegisterLocalFilerClient(28811, ownerStub, "127.0.0.1")
	pb.RegisterLocalFilerClient(28812, staleStub, "127.0.0.1")

	s3a := &S3ApiServer{
		option: &S3ApiServerOption{
			BucketsPath: "/buckets",
			Filers:      []pb.ServerAddress{staleAddr, ownerAddr},
		},
		filerClient:           wdclient.NewFilerClient([]pb.ServerAddress{staleAddr, ownerAddr}, pb.DialOption{}, ""),
		objectWriteLockClient: ring,
		bucketConfigCache:     NewBucketConfigCache(60),
	}

	entry, err := s3a.resolveObjectEntry(bucket, key)
	if err != nil {
		t.Fatalf("resolveObjectEntry: %v", err)
	}
	if got := string(entry.Extended[s3_constants.ExtETagKey]); got != "fresh-owner-v2" {
		t.Fatalf("resolveObjectEntry ETag = %q, want fresh-owner-v2 from LockRing owner", got)
	}
}

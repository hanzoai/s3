package filer

import (
	"context"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/util"
)

func TestReplay_DoesNotClobberNewerLocalEntry(t *testing.T) {
	_, store := newTestFilerWithStubStore()
	ctx := context.Background()

	t1 := time.Date(2026, 12, 17, 1, 0, 0, 100, time.UTC)
	t2 := t1.Add(2 * time.Second)
	t3 := t2.Add(2 * time.Second)
	t4 := t3.Add(2 * time.Second)

	path := util.NewFullPath("/soak", "obj.bin")

	// Local store already holds v3 written at t3.
	v3 := &Entry{
		FullPath: path,
		Attr:     Attr{Mtime: t3, Ctime: t3, FileSize: 24576},
		Content:  []byte("v3-payload"),
	}
	if err := store.InsertEntry(ctx, v3); err != nil {
		t.Fatalf("InsertEntry v3: %v", err)
	}

	makePbEntry := func(ts time.Time, size uint64, content []byte) *filer_pb.Entry {
		return &filer_pb.Entry{
			Name: "obj.bin",
			Attributes: &filer_pb.FuseAttributes{
				Mtime:    ts.Unix(),
				MtimeNs:  int32(ts.Nanosecond()),
				Ctime:    ts.Unix(),
				CtimeNs:  int32(ts.Nanosecond()),
				FileSize: size,
			},
			Content: content,
		}
	}

	// 1. Stale overwrite (v1 -> v2 at t2 < t3) must NOT overwrite v3.
	if err := Replay(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t2.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: makePbEntry(t1, 8192, []byte("v1")),
			NewEntry: makePbEntry(t2, 12288, []byte("v2")),
		},
	}); err != nil {
		t.Fatalf("Replay stale overwrite: %v", err)
	}
	got, err := store.FindEntry(ctx, path)
	if err != nil {
		t.Fatalf("FindEntry after stale overwrite: %v", err)
	}
	if string(got.Content) != "v3-payload" {
		t.Fatalf("stale replay overwrite clobbered v3: got %q", string(got.Content))
	}

	// 2. Stale delete (at t2 < t3) must NOT delete v3.
	if err := Replay(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t2.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: makePbEntry(t2, 12288, []byte("v2")),
		},
	}); err != nil {
		t.Fatalf("Replay stale delete: %v", err)
	}
	got, err = store.FindEntry(ctx, path)
	if err != nil {
		t.Fatalf("FindEntry after stale delete: %v", err)
	}
	if string(got.Content) != "v3-payload" {
		t.Fatalf("stale replay delete clobbered v3: got %q", string(got.Content))
	}

	// 3. Stale create (at t1 < t3) must NOT overwrite v3.
	if err := Replay(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t1.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			NewEntry: makePbEntry(t1, 8192, []byte("v1")),
		},
	}); err != nil {
		t.Fatalf("Replay stale create: %v", err)
	}
	got, err = store.FindEntry(ctx, path)
	if err != nil {
		t.Fatalf("FindEntry after stale create: %v", err)
	}
	if string(got.Content) != "v3-payload" {
		t.Fatalf("stale replay create clobbered v3: got %q", string(got.Content))
	}

	// 4. Newer overwrite (v3 -> v4 at t4 > t3) MUST apply.
	if err := Replay(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t4.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: makePbEntry(t3, 24576, []byte("v3-payload")),
			NewEntry: makePbEntry(t4, 32768, []byte("v4-payload")),
		},
	}); err != nil {
		t.Fatalf("Replay newer overwrite: %v", err)
	}
	got, err = store.FindEntry(ctx, path)
	if err != nil {
		t.Fatalf("FindEntry after newer overwrite: %v", err)
	}
	if string(got.Content) != "v4-payload" {
		t.Fatalf("newer replay overwrite did not apply: got %q", string(got.Content))
	}

	// 5. Newer delete (at t4+1s) MUST delete.
	t5 := t4.Add(time.Second)
	if err := Replay(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t5.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: makePbEntry(t4, 32768, []byte("v4-payload")),
		},
	}); err != nil {
		t.Fatalf("Replay newer delete: %v", err)
	}
	if _, err := store.FindEntry(ctx, path); err != filer_pb.ErrNotFound {
		t.Fatalf("expected ErrNotFound after newer delete, got %v", err)
	}
}

func TestReplayWithTracker_PreventsZombieResurrection(t *testing.T) {
	_, store := newTestFilerWithStubStore()
	tracker := NewReplayTracker()
	ctx := context.Background()

	t1 := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	t2 := t1.Add(3 * time.Second)
	t3 := t2.Add(3 * time.Second)

	path := util.NewFullPath("/soak", "deleted.bin")
	makePbEntry := func(ts time.Time, content []byte) *filer_pb.Entry {
		return &filer_pb.Entry{
			Name: "deleted.bin",
			Attributes: &filer_pb.FuseAttributes{
				Mtime:    ts.Unix(),
				MtimeNs:  int32(ts.Nanosecond()),
				Ctime:    ts.Unix(),
				CtimeNs:  int32(ts.Nanosecond()),
				FileSize: uint64(len(content)),
			},
			Content: content,
		}
	}

	// Peer B replays DELETE at t2 FIRST (out of order relative to Peer A).
	if err := ReplayWithTracker(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t2.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			OldEntry: makePbEntry(t1, []byte("v1")),
		},
	}, tracker); err != nil {
		t.Fatalf("Replay delete at t2: %v", err)
	}

	// Peer A replays older CREATE at t1 AFTER t2 delete -> must NOT resurrect!
	if err := ReplayWithTracker(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t1.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			NewEntry: makePbEntry(t1, []byte("v1")),
		},
	}, tracker); err != nil {
		t.Fatalf("Replay stale create at t1: %v", err)
	}
	if _, err := store.FindEntry(ctx, path); err != filer_pb.ErrNotFound {
		t.Fatalf("zombie resurrection! stale create at t1 resurrected entry deleted at t2: err=%v", err)
	}

	// A genuinely newer RECREATE at t3 > t2 MUST succeed.
	if err := ReplayWithTracker(store, &filer_pb.SubscribeMetadataResponse{
		Directory: "/soak",
		TsNs:      t3.UnixNano(),
		EventNotification: &filer_pb.EventNotification{
			NewEntry: makePbEntry(t3, []byte("v3-recreated")),
		},
	}, tracker); err != nil {
		t.Fatalf("Replay newer recreate at t3: %v", err)
	}
	got, err := store.FindEntry(ctx, path)
	if err != nil {
		t.Fatalf("FindEntry after recreate at t3: %v", err)
	}
	if string(got.Content) != "v3-recreated" {
		t.Fatalf("unexpected recreated payload: %q", string(got.Content))
	}
}

package storage

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/s3/s3/storage/backend"
)

type syncCounter struct {
	backend.BackendStorageFile
	syncs int
	err   error
}

func (s *syncCounter) Sync() error { s.syncs++; return s.err }

// A compacted copy never has more than compactSyncBytes and one needle unsynced.
func TestCompactPaceSyncsAsTheCopyGrows(t *testing.T) {
	const needle = 3 << 20
	dst := &syncCounter{}
	pace := newCompactPace(context.Background(), dst, nil)
	var sinceSync, most int64
	for range 100 {
		before := dst.syncs
		sinceSync += needle
		if err := pace.wrote(needle); err != nil {
			t.Fatal(err)
		}
		most = max(most, sinceSync)
		if dst.syncs > before {
			sinceSync = 0
		}
	}
	if most >= compactSyncBytes+needle {
		t.Fatalf("%d bytes waited unsynced, want under %d", most, compactSyncBytes+needle)
	}
	if want := 100 * needle / (compactSyncBytes + needle); dst.syncs < want {
		t.Fatalf("%d syncs, want at least %d", dst.syncs, want)
	}
}

func TestCompactPaceReportsAFailedSync(t *testing.T) {
	full := errors.New("no space left")
	pace := newCompactPace(context.Background(), &syncCounter{err: full}, nil)
	if err := pace.wrote(compactSyncBytes); !errors.Is(err, full) {
		t.Fatalf("got %v, want the sync's own error", err)
	}
}

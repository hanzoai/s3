package wdclient

import (
	"testing"

	"hanzo.ai/s3/s3/pb"
)

// TestApplyDiscoveredFilers_PreservesPrimaryLocalityAcrossPortForms verifies
// that when a gateway starts with colocated primary filer "s3-0:8888" and
// master discovery reports "s3-0:8888.18888" alongside peers, the primary
// locality, ordering, currentFiler pointer, and health counters are preserved
// deterministically rather than scrambled by Go map iteration order.
func TestApplyDiscoveredFilers_PreservesPrimaryLocalityAcrossPortForms(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		fc := NewFilerClient([]pb.ServerAddress{
			"s3-0.svc:8888",
			"s3-1.svc:8888",
			"s3-2.svc:8888",
		}, pb.DialOption{}, "dc1")

		// Seed a health counter on s3-1 to ensure survivor health is retained.
		fc.RecordFilerFailure("s3-1.svc:8888")

		snapshot := map[pb.ServerAddress]struct{}{
			"s3-2.svc:8888.18888": {},
			"s3-1.svc:8888.18888": {},
			"s3-0.svc:8888.18888": {},
			"s3-3.svc:8888.18888": {},
		}
		fc.applyDiscoveredFilers(snapshot)

		if got := fc.GetCurrentFiler(); got != "s3-0.svc:8888.18888" {
			t.Fatalf("iter %d: currentFiler = %q, want colocated primary s3-0.svc:8888.18888", iter, got)
		}
		all := fc.GetAllFilers()
		want := []pb.ServerAddress{
			"s3-0.svc:8888.18888",
			"s3-1.svc:8888.18888",
			"s3-2.svc:8888.18888",
			"s3-3.svc:8888.18888",
		}
		if len(all) != len(want) {
			t.Fatalf("iter %d: GetAllFilers = %v, want %v", iter, all, want)
		}
		for i := range want {
			if all[i] != want[i] {
				t.Fatalf("iter %d: all[%d] = %q, want %q (full=%v)", iter, i, all[i], want[i], all)
			}
		}

		// Verify survivor health counter on s3-1 survived address normalization.
		fc.filerAddressesMu.RLock()
		s31Failures := fc.filerHealth[1].failureCount
		fc.filerAddressesMu.RUnlock()
		if s31Failures != 1 {
			t.Fatalf("iter %d: s3-1 failureCount = %d, want 1", iter, s31Failures)
		}
	}
}

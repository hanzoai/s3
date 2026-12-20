package topology

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"hanzo.ai/s3/s3/storage/super_block"
)

func mustPolicy(t *testing.T, code string) *super_block.ReplicaPlacement {
	t.Helper()
	rp, err := super_block.NewReplicaPlacementFromString(code)
	if err != nil {
		t.Fatalf("NewReplicaPlacementFromString(%q): %v", code, err)
	}
	return rp
}

func TestValidatePlacementTarget_RejectsImpossibleTargets(t *testing.T) {
	rp010 := mustPolicy(t, "010")
	rp020 := mustPolicy(t, "020")
	const GiB = int64(1024 * 1024 * 1024)

	t.Run("rejects 020 with only 2 healthy racks", func(t *testing.T) {
		domains := []FailureDomain{
			{ID: "node-a", DataCenter: "dc1", Rack: "r1", State: DomainHealthy, FreeBytes: 1000 * GiB, ReserveBytes: 50 * GiB, StagingBytes: 60 * GiB},
			{ID: "node-b", DataCenter: "dc1", Rack: "r2", State: DomainHealthy, FreeBytes: 1000 * GiB, ReserveBytes: 50 * GiB, StagingBytes: 60 * GiB},
			{ID: "node-c", DataCenter: "dc1", Rack: "r3", State: DomainFailed, FreeBytes: 1000 * GiB, ReserveBytes: 50 * GiB, StagingBytes: 60 * GiB},
		}
		vols := []VolumePlacement{{VolumeID: 1, Policy: rp010, SizeBytes: 10 * GiB, ObservedDomains: []string{"node-a", "node-b"}}}
		err := ValidatePlacementTarget(domains, vols, rp020)
		if !errors.Is(err, ErrImpossibleTarget) {
			t.Fatalf("expected ErrImpossibleTarget for 020 with 2 healthy racks, got %v", err)
		}
	})

	t.Run("rejects 020 when usable byte headroom after reserve+staging is insufficient", func(t *testing.T) {
		// node-c has 200 GiB free, 50 GiB reserve, 60 GiB staging -> only 90 GiB usable,
		// so placing 180 GiB of extra 3rd-copy volumes onto node-c must be rejected.
		domains := []FailureDomain{
			{ID: "node-a", DataCenter: "dc1", Rack: "r1", State: DomainHealthy, FreeBytes: 1200 * GiB, ReserveBytes: 180 * GiB, StagingBytes: 60 * GiB},
			{ID: "node-b", DataCenter: "dc1", Rack: "r2", State: DomainHealthy, FreeBytes: 380 * GiB, ReserveBytes: 90 * GiB, StagingBytes: 60 * GiB},
			{ID: "node-c", DataCenter: "dc1", Rack: "r3", State: DomainHealthy, FreeBytes: 200 * GiB, ReserveBytes: 50 * GiB, StagingBytes: 60 * GiB},
		}
		vols := []VolumePlacement{
			{VolumeID: 1, Policy: rp010, SizeBytes: 60 * GiB, ObservedDomains: []string{"node-a", "node-b"}},
			{VolumeID: 2, Policy: rp010, SizeBytes: 60 * GiB, ObservedDomains: []string{"node-a", "node-b"}},
			{VolumeID: 3, Policy: rp010, SizeBytes: 60 * GiB, ObservedDomains: []string{"node-a", "node-b"}},
		}
		err := ValidatePlacementTarget(domains, vols, rp020)
		if !errors.Is(err, ErrImpossibleTarget) {
			t.Fatalf("expected ErrImpossibleTarget when headroom exhausted, got %v", err)
		}
	})

	t.Run("accepts 020 when all 3 racks have headroom", func(t *testing.T) {
		domains := []FailureDomain{
			{ID: "node-a", DataCenter: "dc1", Rack: "r1", State: DomainHealthy, FreeBytes: 1000 * GiB, ReserveBytes: 50 * GiB, StagingBytes: 60 * GiB},
			{ID: "node-b", DataCenter: "dc1", Rack: "r2", State: DomainHealthy, FreeBytes: 1000 * GiB, ReserveBytes: 50 * GiB, StagingBytes: 60 * GiB},
			{ID: "node-c", DataCenter: "dc1", Rack: "r3", State: DomainHealthy, FreeBytes: 1000 * GiB, ReserveBytes: 50 * GiB, StagingBytes: 60 * GiB},
		}
		vols := []VolumePlacement{
			{VolumeID: 1, Policy: rp010, SizeBytes: 60 * GiB, ObservedDomains: []string{"node-a", "node-b"}},
		}
		if err := ValidatePlacementTarget(domains, vols, rp020); err != nil {
			t.Fatalf("expected feasible 020 target, got %v", err)
		}
	})
}

func TestBuildDeterministicPlacementPlan_JoinDrainFailRejoinAndBackoff(t *testing.T) {
	rp010 := mustPolicy(t, "010")
	const GiB = int64(1024 * 1024 * 1024)
	limits := PlanLimits{
		MaxBandwidthBytesPerSec: 128 * 1024 * 1024,
		MaxIOPS:                 1000,
		MaxMemoryBytes:          256 * 1024 * 1024,
		MaxConcurrency:          4,
		LoadBackoffThreshold:    0.75,
	}

	// Reject zero limits.
	if _, err := BuildDeterministicPlacementPlan(1, nil, nil, PlanLimits{}, 0); !errors.Is(err, ErrInvalidPlanLimits) {
		t.Fatalf("expected ErrInvalidPlanLimits, got %v", err)
	}

	// Node-a healthy, node-b draining, node-c failed, node-d joining -> 2 healthy/joining racks available.
	domainsA := []FailureDomain{
		{ID: "node-a", DataCenter: "dc1", Rack: "r1", State: DomainHealthy, FreeBytes: 500 * GiB, ReserveBytes: 25 * GiB, StagingBytes: 30 * GiB, LoadFactor: 0.30, ReplicationLagMs: 12},
		{ID: "node-b", DataCenter: "dc1", Rack: "r2", State: DomainDraining, FreeBytes: 500 * GiB, ReserveBytes: 25 * GiB, StagingBytes: 30 * GiB, LoadFactor: 0.25, ReplicationLagMs: 15},
		{ID: "node-c", DataCenter: "dc1", Rack: "r3", State: DomainFailed, FreeBytes: 0, ReserveBytes: 25 * GiB, StagingBytes: 30 * GiB},
		{ID: "node-d", DataCenter: "dc1", Rack: "r4", State: DomainJoining, FreeBytes: 800 * GiB, ReserveBytes: 40 * GiB, StagingBytes: 30 * GiB, LoadFactor: 0.10, ReplicationLagMs: 5},
	}
	// Reversed input order must yield byte-identical plan (determinism).
	domainsB := []FailureDomain{domainsA[3], domainsA[2], domainsA[1], domainsA[0]}

	volsA := []VolumePlacement{
		{VolumeID: 20, Policy: rp010, SizeBytes: 10 * GiB, ObservedDomains: []string{"node-a", "node-b"}},                            // draining replacement
		{VolumeID: 10, Policy: rp010, SizeBytes: 10 * GiB, ObservedDomains: []string{"node-a", "node-c"}},                            // under-replicated (node-c failed)
		{VolumeID: 30, Policy: rp010, SizeBytes: 10 * GiB, ObservedDomains: []string{"node-a", "node-b"}, AmbiguousDivergence: true}, // quarantine
	}
	volsB := []VolumePlacement{volsA[2], volsA[1], volsA[0]}

	plan1, err := BuildDeterministicPlacementPlan(7, domainsA, volsA, limits, 0)
	if err != nil {
		t.Fatalf("BuildDeterministicPlacementPlan A: %v", err)
	}
	plan2, err := BuildDeterministicPlacementPlan(7, domainsB, volsB, limits, 0)
	if err != nil {
		t.Fatalf("BuildDeterministicPlacementPlan B: %v", err)
	}
	if !plan1.ReadOnly || plan1.PlacementGeneration != 7 {
		t.Fatalf("expected read-only plan at gen 7, got ReadOnly=%v gen=%d", plan1.ReadOnly, plan1.PlacementGeneration)
	}
	if !reflect.DeepEqual(plan1, plan2) {
		t.Fatalf("plan is non-deterministic across input orderings:\nplan1=%+v\nplan2=%+v", plan1, plan2)
	}

	// Expected order:
	// 1. vol 30 QuarantineForReview (ambiguous copy preserved!)
	// 2. vol 10 CopyVerify (node-a -> node-d, under-replicated prio 1)
	// 3. vol 20 CopyVerify (node-a -> node-d, draining prio 2)
	// 4. vol 20 RetireAfterCommit (node-b, prio 3 — AFTER copy!)
	if len(plan1.Moves) != 4 {
		t.Fatalf("expected 4 planned moves, got %d: %+v", len(plan1.Moves), plan1.Moves)
	}
	if plan1.Moves[0].VolumeID != 30 || plan1.Moves[0].Action != MoveActionQuarantineForReview {
		t.Fatalf("move 0 want vol 30 quarantine, got %+v", plan1.Moves[0])
	}
	if plan1.Moves[1].VolumeID != 10 || plan1.Moves[1].Action != MoveActionCopyVerify || plan1.Moves[1].TargetDomain != "node-d" {
		t.Fatalf("move 1 want vol 10 copy->node-d, got %+v", plan1.Moves[1])
	}
	if plan1.Moves[2].VolumeID != 20 || plan1.Moves[2].Action != MoveActionCopyVerify || plan1.Moves[2].TargetDomain != "node-d" {
		t.Fatalf("move 2 want vol 20 copy->node-d, got %+v", plan1.Moves[2])
	}
	if plan1.Moves[3].VolumeID != 20 || plan1.Moves[3].Action != MoveActionRetireAfterCommit || plan1.Moves[3].SourceDomain != "node-b" {
		t.Fatalf("move 3 want vol 20 retire node-b, got %+v", plan1.Moves[3])
	}

	// Under high load (0.85 >= 0.75), concurrency must back off to 1 and support bounded cursor resumption.
	domainsLoaded := append([]FailureDomain(nil), domainsA...)
	domainsLoaded[0].LoadFactor = 0.85
	step1, err := BuildDeterministicPlacementPlan(7, domainsLoaded, volsA, limits, 0)
	if err != nil {
		t.Fatalf("loaded step1: %v", err)
	}
	if !step1.BackoffActive || step1.EffectiveConcurrency != 1 || len(step1.Moves) != 1 || step1.NextCursor != 1 {
		t.Fatalf("expected load backoff conc=1 nextCursor=1, got %+v", step1)
	}
	step2, err := BuildDeterministicPlacementPlan(7, domainsLoaded, volsA, limits, step1.NextCursor)
	if err != nil {
		t.Fatalf("loaded step2: %v", err)
	}
	if len(step2.Moves) != 1 || step2.Moves[0].VolumeID != 10 || step2.NextCursor != 2 {
		t.Fatalf("expected resumed move vol 10 at cursor 2, got %+v", step2)
	}

	// Under critical load (>= 0.95), pause movement completely (effectiveConc=0).
	domainsLoaded[0].LoadFactor = 0.97
	paused, err := BuildDeterministicPlacementPlan(7, domainsLoaded, volsA, limits, 1)
	if err != nil {
		t.Fatalf("critical load plan: %v", err)
	}
	if !paused.BackoffActive || paused.EffectiveConcurrency != 0 || len(paused.Moves) != 0 || paused.NextCursor != 1 {
		t.Fatalf("expected paused plan under critical load, got %+v", paused)
	}
}

func TestReconcileReplicaPair_VersionChecksumTombstoneAndAmbiguous(t *testing.T) {
	t.Run("identical replicas", func(t *testing.T) {
		a := []NeedleDigest{{Key: 1, Size: 100, Version: 10, Checksum: 0xaaa}}
		out := ReconcileReplicaPair(1, "node-a", a, "node-b", a)
		if out.Status != ReconcileIdentical || out.PreserveBothForReview {
			t.Fatalf("expected identical, got %+v", out)
		}
	})

	t.Run("strict superset with newer tombstone wins cleanly", func(t *testing.T) {
		left := []NeedleDigest{
			{Key: 1, Size: 100, Version: 20, Checksum: 0xbbb}, // newer version
			{Key: 2, Size: 200, Version: 10, Checksum: 0xccc}, // extra live key
			{Key: 3, Deleted: true, TombstoneTsNs: 30},        // newer tombstone beats right's v10
		}
		right := []NeedleDigest{
			{Key: 1, Size: 100, Version: 10, Checksum: 0xaaa},
			{Key: 3, Size: 50, Version: 10, Checksum: 0xddd},
		}
		out := ReconcileReplicaPair(2, "node-a", left, "node-b", right)
		if out.Status != ReconcileStrictSuperset || out.AuthoritativeDomain != "node-a" || out.PreserveBothForReview {
			t.Fatalf("expected strict superset node-a, got %+v", out)
		}
		if len(out.TombstonesToPropagate) != 1 || out.TombstonesToPropagate[0] != 3 {
			t.Fatalf("expected tombstone propagation for key 3, got %+v", out.TombstonesToPropagate)
		}
	})

	t.Run("bidirectional disjoint live keys preserved as ambiguous", func(t *testing.T) {
		left := []NeedleDigest{{Key: 1, Size: 100, Version: 10, Checksum: 0x1}, {Key: 2, Size: 100, Version: 10, Checksum: 0x2}}
		right := []NeedleDigest{{Key: 1, Size: 100, Version: 10, Checksum: 0x1}, {Key: 3, Size: 100, Version: 10, Checksum: 0x3}}
		out := ReconcileReplicaPair(64, "node-a", left, "node-b", right)
		if out.Status != ReconcileAmbiguous || !out.PreserveBothForReview {
			t.Fatalf("expected ambiguous preserve-both, got %+v", out)
		}
	})

	t.Run("same version checksum conflict preserved as ambiguous", func(t *testing.T) {
		left := []NeedleDigest{{Key: 1, Size: 100, Version: 10, Checksum: 0x1111}}
		right := []NeedleDigest{{Key: 1, Size: 100, Version: 10, Checksum: 0x2222}}
		out := ReconcileReplicaPair(69, "node-a", left, "node-b", right)
		if out.Status != ReconcileAmbiguous || !out.PreserveBothForReview || len(out.ConflictingKeys) != 1 {
			t.Fatalf("expected checksum conflict preserve-both, got %+v", out)
		}
	})
}

func TestExecuteFencedMove_CopyVerifyBeforeCommitBeforeRetire(t *testing.T) {
	move := PlacementMove{
		VolumeID:           42,
		Action:             MoveActionCopyVerify,
		SourceDomain:       "node-b",
		TargetDomain:       "node-d",
		SizeBytes:          1024,
		ExpectedGeneration: 5,
	}

	t.Run("copy/verify failure prevents commit and retire", func(t *testing.T) {
		committed, retired := false, false
		_, _, err := ExecuteFencedMove(context.Background(), move,
			func(context.Context, PlacementMove) error { return errors.New("checksum mismatch") },
			func(context.Context, uint64) (uint64, uint64, error) { committed = true; return 6, 1, nil },
			func(context.Context, PlacementMove) error { retired = true; return nil },
		)
		if err == nil || committed || retired {
			t.Fatalf("expected copy failure to block commit & retire: err=%v committed=%v retired=%v", err, committed, retired)
		}
	})

	t.Run("fenced commit rejection prevents retire", func(t *testing.T) {
		retired := false
		_, _, err := ExecuteFencedMove(context.Background(), move,
			func(context.Context, PlacementMove) error { return nil },
			func(context.Context, uint64) (uint64, uint64, error) { return 0, 0, errors.New("stale writer epoch") },
			func(context.Context, PlacementMove) error { retired = true; return nil },
		)
		if err == nil || retired {
			t.Fatalf("expected commit rejection to block retire: err=%v retired=%v", err, retired)
		}
	})

	t.Run("quarantined move refuses automatic execution", func(t *testing.T) {
		qMove := move
		qMove.Action = MoveActionQuarantineForReview
		_, _, err := ExecuteFencedMove(context.Background(), qMove,
			func(context.Context, PlacementMove) error { t.Fatal("should not copy quarantined volume"); return nil },
			func(context.Context, uint64) (uint64, uint64, error) {
				t.Fatal("should not commit quarantined volume")
				return 0, 0, nil
			},
			nil,
		)
		if err == nil {
			t.Fatal("expected error for quarantined move")
		}
	})

	t.Run("happy path executes copy -> commit -> retire in strict order", func(t *testing.T) {
		var seq []string
		gen, epoch, err := ExecuteFencedMove(context.Background(), move,
			func(context.Context, PlacementMove) error { seq = append(seq, "copy+verify"); return nil },
			func(context.Context, uint64) (uint64, uint64, error) {
				seq = append(seq, "quasar-commit")
				return 6, 3, nil
			},
			func(context.Context, PlacementMove) error { seq = append(seq, "retire"); return nil },
		)
		if err != nil {
			t.Fatalf("ExecuteFencedMove: %v", err)
		}
		if gen != 6 || epoch != 3 || !reflect.DeepEqual(seq, []string{"copy+verify", "quasar-commit", "retire"}) {
			t.Fatalf("unexpected order/result: gen=%d epoch=%d seq=%v", gen, epoch, seq)
		}
	})
}

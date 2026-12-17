package topology

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"hanzo.ai/s3/s3/storage/super_block"
)

// DomainState describes the lifecycle state of a storage failure domain.
type DomainState string

const (
	DomainHealthy  DomainState = "healthy"
	DomainJoining  DomainState = "joining"
	DomainDraining DomainState = "draining"
	DomainFailed   DomainState = "failed"
)

// FailureDomain captures capacity, reserve, staging headroom, lag, and load
// for one placement node within a data center / rack failure hierarchy.
type FailureDomain struct {
	ID               string
	DataCenter       string
	Rack             string
	State            DomainState
	TotalBytes       int64
	FreeBytes        int64
	ReserveBytes     int64
	StagingBytes     int64
	LoadFactor       float64 // 0.0 (idle) .. 1.0 (saturated)
	ReplicationLagMs int64
}

// UsableHeadroomBytes returns bytes safely available for new replicas after
// honoring reserve floors and compaction/copy staging headroom.
func (d FailureDomain) UsableHeadroomBytes() int64 {
	usable := d.FreeBytes - d.ReserveBytes - d.StagingBytes
	if usable < 0 {
		return 0
	}
	return usable
}

// VolumePlacement captures the desired vs observed placement of one volume.
type VolumePlacement struct {
	VolumeID            uint32
	Collection          string
	Policy              *super_block.ReplicaPlacement
	SizeBytes           int64
	ObservedDomains     []string
	AmbiguousDivergence bool
	MaxLagMs            int64
}

// PolicySummary aggregates desired vs observed replica counts per policy string.
type PolicySummary struct {
	Policy           string
	Volumes          int
	DesiredReplicas  int
	ObservedReplicas int
	UnderReplicated  int
	OverReplicated   int
	Ambiguous        int
}

// PlanLimits bounds movement work for bandwidth, I/O, memory, concurrency, and
// load-based backoff.
type PlanLimits struct {
	MaxBandwidthBytesPerSec int64
	MaxIOPS                 int64
	MaxMemoryBytes          int64
	MaxConcurrency          int
	LoadBackoffThreshold    float64 // e.g. 0.75; above this, concurrency throttles
}

// MoveAction identifies the type of read-only planned movement.
type MoveAction string

const (
	MoveActionCopyVerify          MoveAction = "copy_and_verify"
	MoveActionRetireAfterCommit   MoveAction = "retire_after_commit"
	MoveActionQuarantineForReview MoveAction = "quarantine_for_review"
)

// PlacementMove is one deterministic, read-only step in a movement plan.
type PlacementMove struct {
	VolumeID           uint32
	Action             MoveAction
	SourceDomain       string
	TargetDomain       string
	SizeBytes          int64
	Priority           int // 1 = under-replicated, 2 = draining replacement, 3 = over-replicated retire
	ExpectedGeneration uint64
	Reason             string
}

// PlacementPlan is a strictly read-only, deterministic placement plan bound to
// a specific Quasar PlacementGeneration.
type PlacementPlan struct {
	ReadOnly             bool
	PlacementGeneration  uint64
	Policies             []PolicySummary
	HeadroomByDomain     map[string]int64
	MaxLagMs             int64
	Limits               PlanLimits
	EffectiveConcurrency int
	BackoffActive        bool
	Moves                []PlacementMove
	NextCursor           int
	TotalPlannedMoves    int
}

var (
	ErrImpossibleTarget  = errors.New("placement target impossible")
	ErrInvalidPlanLimits = errors.New("invalid placement plan limits")
)

// ValidatePlacementTarget checks whether the cluster's healthy failure domains
// and usable byte headroom (after reserve + staging) can satisfy targetPolicy
// across all provided volumes. Returns ErrImpossibleTarget when infeasible.
func ValidatePlacementTarget(domains []FailureDomain, vols []VolumePlacement, targetPolicy *super_block.ReplicaPlacement) error {
	if targetPolicy == nil {
		return fmt.Errorf("%w: nil replica policy", ErrImpossibleTarget)
	}
	desired := targetPolicy.GetCopyCount()
	healthy := make([]FailureDomain, 0, len(domains))
	racks := make(map[string]struct{})
	dcs := make(map[string]struct{})
	byID := make(map[string]FailureDomain, len(domains))
	for _, d := range domains {
		byID[d.ID] = d
		if d.State == DomainHealthy || d.State == DomainJoining {
			healthy = append(healthy, d)
			racks[d.DataCenter+"/"+d.Rack] = struct{}{}
			dcs[d.DataCenter] = struct{}{}
		}
	}
	if len(healthy) < desired {
		return fmt.Errorf("%w: policy %s requires %d domains, only %d healthy", ErrImpossibleTarget, targetPolicy, desired, len(healthy))
	}
	if targetPolicy.DiffDataCenterCount+1 > len(dcs) {
		return fmt.Errorf("%w: policy %s requires %d distinct data centers, only %d healthy", ErrImpossibleTarget, targetPolicy, targetPolicy.DiffDataCenterCount+1, len(dcs))
	}
	if targetPolicy.DiffRackCount+1 > len(racks) {
		return fmt.Errorf("%w: policy %s requires %d distinct racks, only %d healthy", ErrImpossibleTarget, targetPolicy, targetPolicy.DiffRackCount+1, len(racks))
	}

	// Simulate worst-case per-domain additional bytes required to reach target.
	remHeadroom := make(map[string]int64, len(healthy))
	for _, d := range healthy {
		remHeadroom[d.ID] = d.UsableHeadroomBytes()
	}
	sortedVols := append([]VolumePlacement(nil), vols...)
	sort.Slice(sortedVols, func(i, j int) bool { return sortedVols[i].VolumeID < sortedVols[j].VolumeID })
	for _, v := range sortedVols {
		have := make(map[string]struct{}, len(v.ObservedDomains))
		haveRacks := make(map[string]struct{}, len(v.ObservedDomains))
		healthyCount := 0
		for _, id := range v.ObservedDomains {
			if d, ok := byID[id]; ok && (d.State == DomainHealthy || d.State == DomainJoining) {
				have[id] = struct{}{}
				haveRacks[d.DataCenter+"/"+d.Rack] = struct{}{}
				healthyCount++
			}
		}
		need := desired - healthyCount
		for need > 0 {
			bestID := ""
			bestHeadroom := int64(-1)
			for _, d := range healthy {
				if _, exists := have[d.ID]; exists {
					continue
				}
				if targetPolicy.DiffRackCount > 0 {
					if _, usedRack := haveRacks[d.DataCenter+"/"+d.Rack]; usedRack {
						continue
					}
				}
				hr := remHeadroom[d.ID]
				if hr >= v.SizeBytes && (hr > bestHeadroom || (hr == bestHeadroom && d.ID < bestID)) {
					bestHeadroom = hr
					bestID = d.ID
				}
			}
			if bestID == "" {
				return fmt.Errorf("%w: insufficient byte headroom above reserve+staging for volume %d (%d bytes) under policy %s",
					ErrImpossibleTarget, v.VolumeID, v.SizeBytes, targetPolicy)
			}
			remHeadroom[bestID] -= v.SizeBytes
			have[bestID] = struct{}{}
			haveRacks[byID[bestID].DataCenter+"/"+byID[bestID].Rack] = struct{}{}
			need--
		}
	}
	return nil
}

// BuildDeterministicPlacementPlan inspects current domains and volumes and
// returns a read-only, deterministic, bounded movement plan without mutating
// any live state.
func BuildDeterministicPlacementPlan(gen uint64, domains []FailureDomain, vols []VolumePlacement, limits PlanLimits, startCursor int) (*PlacementPlan, error) {
	if limits.MaxBandwidthBytesPerSec <= 0 || limits.MaxIOPS <= 0 || limits.MaxMemoryBytes <= 0 || limits.MaxConcurrency <= 0 {
		return nil, fmt.Errorf("%w: bandwidth, iops, memory, and concurrency limits must be positive", ErrInvalidPlanLimits)
	}
	if limits.LoadBackoffThreshold <= 0 || limits.LoadBackoffThreshold > 1 {
		limits.LoadBackoffThreshold = 0.75
	}

	byID := make(map[string]FailureDomain, len(domains))
	headroom := make(map[string]int64, len(domains))
	maxLag := int64(0)
	maxLoad := 0.0
	healthy := make([]FailureDomain, 0, len(domains))
	for _, d := range domains {
		byID[d.ID] = d
		headroom[d.ID] = d.UsableHeadroomBytes()
		if d.ReplicationLagMs > maxLag {
			maxLag = d.ReplicationLagMs
		}
		if d.State == DomainHealthy || d.State == DomainJoining {
			healthy = append(healthy, d)
			if d.LoadFactor > maxLoad {
				maxLoad = d.LoadFactor
			}
		}
	}
	sort.Slice(healthy, func(i, j int) bool { return healthy[i].ID < healthy[j].ID })

	effectiveConc := limits.MaxConcurrency
	backoff := false
	if maxLoad >= 0.95 {
		backoff = true
		effectiveConc = 0
	} else if maxLoad >= limits.LoadBackoffThreshold {
		backoff = true
		if effectiveConc > 1 {
			effectiveConc = 1
		}
	}

	policyMap := make(map[string]*PolicySummary)
	sortedVols := append([]VolumePlacement(nil), vols...)
	sort.Slice(sortedVols, func(i, j int) bool { return sortedVols[i].VolumeID < sortedVols[j].VolumeID })

	var allMoves []PlacementMove
	simHeadroom := make(map[string]int64, len(headroom))
	for k, v := range headroom {
		simHeadroom[k] = v
	}

	for _, v := range sortedVols {
		pol := v.Policy
		if pol == nil {
			pol = &super_block.ReplicaPlacement{}
		}
		psKey := pol.String()
		ps, ok := policyMap[psKey]
		if !ok {
			ps = &PolicySummary{Policy: psKey}
			policyMap[psKey] = ps
		}
		desired := pol.GetCopyCount()
		ps.Volumes++
		ps.DesiredReplicas += desired
		if v.MaxLagMs > maxLag {
			maxLag = v.MaxLagMs
		}

		var healthyReps, drainingReps, failedReps []string
		haveRacks := make(map[string]struct{})
		for _, id := range v.ObservedDomains {
			d, exists := byID[id]
			if !exists || d.State == DomainFailed {
				failedReps = append(failedReps, id)
				continue
			}
			if d.State == DomainDraining {
				drainingReps = append(drainingReps, id)
				continue
			}
			healthyReps = append(healthyReps, id)
			haveRacks[d.DataCenter+"/"+d.Rack] = struct{}{}
		}
		sort.Strings(healthyReps)
		sort.Strings(drainingReps)
		sort.Strings(failedReps)

		observedActive := len(healthyReps) + len(drainingReps)
		ps.ObservedReplicas += observedActive
		if len(healthyReps) < desired {
			ps.UnderReplicated++
		} else if len(healthyReps) > desired {
			ps.OverReplicated++
		}

		// Preserve ambiguous divergent copies for review; never blindly overwrite or retire.
		if v.AmbiguousDivergence {
			ps.Ambiguous++
			allMoves = append(allMoves, PlacementMove{
				VolumeID:           v.VolumeID,
				Action:             MoveActionQuarantineForReview,
				SizeBytes:          v.SizeBytes,
				Priority:           1,
				ExpectedGeneration: gen,
				Reason:             "ambiguous replica divergence preserved for review",
			})
			continue
		}

		// Pick source from healthy replicas first, falling back to draining.
		src := ""
		if len(healthyReps) > 0 {
			src = healthyReps[0]
		} else if len(drainingReps) > 0 {
			src = drainingReps[0]
		}
		if src == "" {
			continue
		}

		haveSet := make(map[string]struct{}, len(healthyReps)+len(drainingReps))
		for _, id := range healthyReps {
			haveSet[id] = struct{}{}
		}
		for _, id := range drainingReps {
			haveSet[id] = struct{}{}
		}

		// Repair under-replicated or replace draining replicas via copy-and-verify FIRST.
		needCopies := desired - len(healthyReps)
		for needCopies > 0 {
			target := ""
			bestHR := int64(-1)
			for _, cand := range healthy {
				if _, exists := haveSet[cand.ID]; exists {
					continue
				}
				if pol.DiffRackCount > 0 {
					if _, used := haveRacks[cand.DataCenter+"/"+cand.Rack]; used {
						continue
					}
				}
				hr := simHeadroom[cand.ID]
				if hr >= v.SizeBytes && (hr > bestHR || (hr == bestHR && cand.ID < target)) {
					bestHR = hr
					target = cand.ID
				}
			}
			if target == "" {
				return nil, fmt.Errorf("%w: volume %d cannot place replica (need %d bytes, policy %s)",
					ErrImpossibleTarget, v.VolumeID, v.SizeBytes, pol)
			}
			prio := 1
			reason := "under-replicated recovery"
			if observedActive >= desired && len(drainingReps) > 0 {
				prio = 2
				reason = "draining domain replacement"
			}
			allMoves = append(allMoves, PlacementMove{
				VolumeID:           v.VolumeID,
				Action:             MoveActionCopyVerify,
				SourceDomain:       src,
				TargetDomain:       target,
				SizeBytes:          v.SizeBytes,
				Priority:           prio,
				ExpectedGeneration: gen,
				Reason:             reason,
			})
			simHeadroom[target] -= v.SizeBytes
			haveSet[target] = struct{}{}
			haveRacks[byID[target].DataCenter+"/"+byID[target].Rack] = struct{}{}
			needCopies--
		}

		// Schedule retirement of draining replicas ONLY after replacement copies exist.
		for _, drainID := range drainingReps {
			allMoves = append(allMoves, PlacementMove{
				VolumeID:           v.VolumeID,
				Action:             MoveActionRetireAfterCommit,
				SourceDomain:       drainID,
				SizeBytes:          v.SizeBytes,
				Priority:           3,
				ExpectedGeneration: gen,
				Reason:             "retire drained replica after copy verification and placement commit",
			})
		}
	}

	// Deterministic ordering: priority -> Copy/Quarantine before Retire -> VolumeID -> TargetDomain -> SourceDomain.
	actionRank := func(a MoveAction) int {
		switch a {
		case MoveActionQuarantineForReview:
			return 0
		case MoveActionCopyVerify:
			return 1
		default:
			return 2
		}
	}
	sort.Slice(allMoves, func(i, j int) bool {
		if allMoves[i].Priority != allMoves[j].Priority {
			return allMoves[i].Priority < allMoves[j].Priority
		}
		ri, rj := actionRank(allMoves[i].Action), actionRank(allMoves[j].Action)
		if ri != rj {
			return ri < rj
		}
		if allMoves[i].VolumeID != allMoves[j].VolumeID {
			return allMoves[i].VolumeID < allMoves[j].VolumeID
		}
		if allMoves[i].TargetDomain != allMoves[j].TargetDomain {
			return allMoves[i].TargetDomain < allMoves[j].TargetDomain
		}
		return allMoves[i].SourceDomain < allMoves[j].SourceDomain
	})

	policies := make([]PolicySummary, 0, len(policyMap))
	for _, ps := range policyMap {
		policies = append(policies, *ps)
	}
	sort.Slice(policies, func(i, j int) bool { return policies[i].Policy < policies[j].Policy })

	if startCursor < 0 {
		startCursor = 0
	}
	if startCursor > len(allMoves) {
		startCursor = len(allMoves)
	}
	sliced := allMoves[startCursor:]
	nextCursor := len(allMoves)
	if effectiveConc == 0 {
		sliced = nil
		nextCursor = startCursor
	} else if len(sliced) > effectiveConc {
		sliced = sliced[:effectiveConc]
		nextCursor = startCursor + effectiveConc
	}

	return &PlacementPlan{
		ReadOnly:             true,
		PlacementGeneration:  gen,
		Policies:             policies,
		HeadroomByDomain:     headroom,
		MaxLagMs:             maxLag,
		Limits:               limits,
		EffectiveConcurrency: effectiveConc,
		BackoffActive:        backoff,
		Moves:                sliced,
		NextCursor:           nextCursor,
		TotalPlannedMoves:    len(allMoves),
	}, nil
}

// NeedleDigest summarizes one object/needle entry for version, checksum, and
// tombstone reconciliation across replicas.
type NeedleDigest struct {
	Key           uint64
	Size          uint32
	Version       uint64
	Checksum      uint32
	Deleted       bool
	TombstoneTsNs int64
}

// ReconcileStatus classifies a replica pair comparison.
type ReconcileStatus string

const (
	ReconcileIdentical      ReconcileStatus = "identical"
	ReconcileStrictSuperset ReconcileStatus = "strict_superset"
	ReconcileAmbiguous      ReconcileStatus = "ambiguous_preserve_both"
)

// ReconciliationOutcome describes the deterministic result of reconciling two
// replicas by version, checksum, and tombstone history.
type ReconciliationOutcome struct {
	VolumeID              uint32
	Status                ReconcileStatus
	AuthoritativeDomain   string
	MissingOnPeer         []uint64
	TombstonesToPropagate []uint64
	ConflictingKeys       []uint64
	PreserveBothForReview bool
}

// ReconcileReplicaPair compares two replicas' needle inventories by version,
// checksum, and tombstone timestamp. Ambiguous divergences (both sides hold
// unique live keys or conflicting checksums at the same version) are preserved
// for review rather than overwritten.
func ReconcileReplicaPair(volID uint32, leftDomain string, left []NeedleDigest, rightDomain string, right []NeedleDigest) ReconciliationOutcome {
	lm := make(map[uint64]NeedleDigest, len(left))
	rm := make(map[uint64]NeedleDigest, len(right))
	allKeysSet := make(map[uint64]struct{}, len(left)+len(right))
	for _, d := range left {
		lm[d.Key] = d
		allKeysSet[d.Key] = struct{}{}
	}
	for _, d := range right {
		rm[d.Key] = d
		allKeysSet[d.Key] = struct{}{}
	}
	allKeys := make([]uint64, 0, len(allKeysSet))
	for k := range allKeysSet {
		allKeys = append(allKeys, k)
	}
	sort.Slice(allKeys, func(i, j int) bool { return allKeys[i] < allKeys[j] })

	var leftAhead, rightAhead []uint64
	var tombstones []uint64
	var conflicts []uint64

	for _, k := range allKeys {
		ld, lok := lm[k]
		rd, rok := rm[k]
		switch {
		case lok && !rok:
			if ld.Deleted {
				tombstones = append(tombstones, k)
			} else {
				leftAhead = append(leftAhead, k)
			}
		case !lok && rok:
			if rd.Deleted {
				tombstones = append(tombstones, k)
			} else {
				rightAhead = append(rightAhead, k)
			}
		default:
			if ld.Deleted && rd.Deleted {
				continue
			}
			if ld.Deleted != rd.Deleted {
				// Newer tombstone beats older live entry; newer live version beats older tombstone;
				// equal/missing timestamps are ambiguous.
				if ld.Deleted {
					if ld.TombstoneTsNs > int64(rd.Version) {
						tombstones = append(tombstones, k)
						leftAhead = append(leftAhead, k)
					} else if int64(rd.Version) > ld.TombstoneTsNs {
						rightAhead = append(rightAhead, k)
					} else {
						conflicts = append(conflicts, k)
					}
				} else {
					if rd.TombstoneTsNs > int64(ld.Version) {
						tombstones = append(tombstones, k)
						rightAhead = append(rightAhead, k)
					} else if int64(ld.Version) > rd.TombstoneTsNs {
						leftAhead = append(leftAhead, k)
					} else {
						conflicts = append(conflicts, k)
					}
				}
				continue
			}
			// Both live.
			if ld.Version == rd.Version {
				if ld.Checksum != rd.Checksum || ld.Size != rd.Size {
					conflicts = append(conflicts, k)
				}
			} else if ld.Version > rd.Version {
				leftAhead = append(leftAhead, k)
			} else {
				rightAhead = append(rightAhead, k)
			}
		}
	}

	out := ReconciliationOutcome{
		VolumeID:              volID,
		TombstonesToPropagate: tombstones,
		ConflictingKeys:       conflicts,
	}
	if len(conflicts) > 0 || (len(leftAhead) > 0 && len(rightAhead) > 0) {
		out.Status = ReconcileAmbiguous
		out.PreserveBothForReview = true
		return out
	}
	if len(leftAhead) == 0 && len(rightAhead) == 0 {
		out.Status = ReconcileIdentical
		return out
	}
	out.Status = ReconcileStrictSuperset
	if len(leftAhead) > 0 {
		out.AuthoritativeDomain = leftDomain
		out.MissingOnPeer = leftAhead
	} else {
		out.AuthoritativeDomain = rightDomain
		out.MissingOnPeer = rightAhead
	}
	return out
}

// ExecuteFencedMove enforces copy-and-verify -> conditional Quasar placement
// commit -> retire old replica. It refuses to commit placement if copy/checksum
// verification fails, and refuses to retire any old replica if conditional
// placement commit is rejected (e.g. stale epoch or generation conflict).
func ExecuteFencedMove(
	ctx context.Context,
	move PlacementMove,
	copyAndVerifyFn func(context.Context, PlacementMove) error,
	commitGenFn func(ctx context.Context, expectedGen uint64) (newGen uint64, epoch uint64, err error),
	retireFn func(context.Context, PlacementMove) error,
) (newGen uint64, epoch uint64, err error) {
	if move.Action == MoveActionQuarantineForReview {
		return 0, 0, fmt.Errorf("volume %d quarantined for review: refusing automatic mutation", move.VolumeID)
	}
	if err := copyAndVerifyFn(ctx, move); err != nil {
		return 0, 0, fmt.Errorf("copy/verify failed (placement not committed, old replica preserved): %w", err)
	}
	newGen, epoch, err = commitGenFn(ctx, move.ExpectedGeneration)
	if err != nil {
		return 0, 0, fmt.Errorf("fenced placement commit rejected (old replica preserved): %w", err)
	}
	if retireFn != nil {
		if rerr := retireFn(ctx, move); rerr != nil {
			return newGen, epoch, fmt.Errorf("retire after commit: %w", rerr)
		}
	}
	return newGen, epoch, nil
}

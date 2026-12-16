package hapreflight

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

type AllocationStore interface {
	AllocateHA(context.Context, contracts.HAReservation, contracts.HAStage, contracts.HAAllocation) error
	HAAllocation(context.Context, string) (contracts.HAAllocation, error)
	HAAllocations(context.Context) ([]contracts.HAAllocation, error)
	CheckHAAllocation(context.Context, string, contracts.HAPreflightReport) error
	ReleaseHAAllocation(context.Context, string) error
}

var ErrAllocationChanged = errors.New("HA allocation no longer matches the active nodes")

// Allocate consumes one verified staging attempt. Only that exact attempt
// may recover an acknowledgement lost after commit. A released identity
// cannot be allocated again, even if the original lease has time left.
func (s Reservations) Allocate(ctx context.Context, stageID string) (contracts.HAAllocation, bool, error) {
	var empty contracts.HAAllocation
	a, r, err := s.Store.HAStage(ctx, stageID)
	if err != nil {
		return empty, false, err
	}
	if r.Plan.SourceProjectID != "" || r.Plan.RecoveryPointID != "" {
		return empty, false, store.ErrHAConflict
	}
	replay := func(cause error) (contracts.HAAllocation, bool, error) {
		existing, err := s.Store.HAAllocation(ctx, r.ID)
		if errors.Is(err, store.ErrNotFound) {
			return empty, false, cause
		}
		if err != nil {
			return empty, false, err
		}
		if existing.State != "allocated" || existing.StageID != a.ID {
			return empty, false, store.ErrHAConflict
		}
		return existing, false, nil
	}
	if a.State != "staged" {
		return replay(ErrStageChanged)
	}
	live, err := s.checkFiles(ctx, a, r)
	if err != nil {
		return replay(err)
	}
	allocation, err := habootstrap.NewAllocation(r, a, time.Now().UTC())
	if err != nil {
		return empty, false, ErrStageChanged
	}
	r.Report = live
	if err := s.Store.AllocateHA(ctx, r, a, allocation); err != nil {
		return replay(err)
	}
	// The allocation and the instruction to discard were committed together.
	// Losing an Agent now must not return the permanent claims to the free pool.
	if err := s.Discard(context.WithoutCancel(ctx), a.ID); err != nil {
		slog.Warn("HA allocation retained with stage cleanup pending", "stage", a.ID)
	}
	return allocation, true, nil
}

// VerifyAllocation is independent of the old lease's deadline and staging
// files. Check current mTLS observations against the pinned node identities
// and recheck ownership after network calls, including concurrent release.
func (s Reservations) VerifyAllocation(ctx context.Context, id string) (contracts.HAAllocation, error) {
	allocation, report, err := s.observeAllocation(ctx, id)
	if err == nil {
		err = s.Store.CheckHAAllocation(ctx, id, report)
	}
	if err != nil {
		return contracts.HAAllocation{}, err
	}
	return allocation, nil
}

// A live observation is only evidence. Each caller must recheck the claims
// and the intended object in the same transaction as its own operation.
func (s Reservations) observeAllocation(ctx context.Context, id string) (contracts.HAAllocation, contracts.HAPreflightReport, error) {
	var empty contracts.HAAllocation
	var none contracts.HAPreflightReport
	allocation, err := s.Store.HAAllocation(ctx, id)
	if err != nil {
		return empty, none, err
	}
	if allocation.State != "allocated" {
		return empty, none, store.ErrNotFound
	}
	a, r, err := s.Store.HAStage(ctx, allocation.StageID)
	if err != nil {
		return empty, none, err
	}
	if a.State != "discarded" {
		return empty, none, ErrCleanupPending
	}
	report, err := s.Checks.Check(store.WithHAAllocation(ctx, id), allocation.Plan)
	if err != nil {
		return empty, none, err
	}
	if r.ID != id || !matches(r, report) {
		return empty, none, ErrAllocationChanged
	}
	return allocation, report, nil
}

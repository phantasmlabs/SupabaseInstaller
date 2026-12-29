package hapreflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type allocationFixture struct {
	stageFixture
	saved               contracts.HAAllocation
	ambiguous           bool
	releasedDuringCheck bool
}

func (f *allocationFixture) AllocateHA(_ context.Context, r contracts.HAReservation, stage contracts.HAStage, record contracts.HAAllocation) error {
	if !r.Report.CheckedAt.After(f.held.Report.CheckedAt) || f.saved.ID != "" || f.attempt != stage {
		return store.ErrHAConflict
	}
	f.saved = record
	f.attempt.State = "discarding"
	if f.ambiguous {
		return errors.New("reply lost after commit")
	}
	return nil
}

func (f *allocationFixture) HAAllocation(_ context.Context, id string) (contracts.HAAllocation, error) {
	if f.saved.ID != id {
		return contracts.HAAllocation{}, store.ErrNotFound
	}
	return f.saved, nil
}

func (f *allocationFixture) CheckHAAllocation(_ context.Context, id string, report contracts.HAPreflightReport) error {
	if f.releasedDuringCheck || id != f.saved.ID {
		return store.ErrNotFound
	}
	if !report.CheckedAt.After(f.held.Report.CheckedAt) {
		return store.ErrHAConflict
	}
	return nil
}

func TestAllocateOnlyNewPlans(t *testing.T) {
	s, f := reservedStage(t)
	stage, err := s.Stage(t.Context(), f.held.ID)
	if err != nil {
		t.Fatal(err)
	}
	clear(f.calls)
	if _, _, err := s.Allocate(t.Context(), stage.ID); !errors.Is(err, store.ErrHAConflict) || len(f.calls) != 0 {
		t.Fatal("migration accepted as fresh bootstrap")
	}
}

func TestAllocatedClaimsSurviveLostAcknowledgement(t *testing.T) {
	checks, agents, plan := fixture()
	for i := range agents.data {
		agents.data[i].LastSeen = time.Now().UTC()
	}
	plan.SourceProjectID, plan.RecoveryPointID = "", ""
	f := &allocationFixture{ambiguous: true}
	f.calls = make(map[string]int)
	s := Reservations{Store: f, Checks: checks, Agent: f}
	r, err := s.Reserve(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Stage(t.Context(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, created, err := s.Allocate(t.Context(), a.ID)
	if err != nil || created || got.ID != r.ID || got.State != "allocated" || f.attempt.State != "discarding" {
		t.Fatalf("commit not recovered: %v", err)
	}
	if _, err := s.VerifyAllocation(t.Context(), r.ID); !errors.Is(err, ErrCleanupPending) {
		t.Fatal("verified before cleanup")
	}
	if err := s.Reconcile(t.Context(), time.Now()); err != nil || f.attempt.State != "discarded" {
		t.Fatal("abandoned cleanup")
	}
	clear(f.calls)
	current, err := s.VerifyAllocation(t.Context(), r.ID)
	if err != nil || current.ConfigSHA256 != got.ConfigSHA256 || len(f.calls) != 0 {
		t.Fatal("recheck relied on temporary files")
	}
	agents.data[1].Generation++
	if _, err := s.VerifyAllocation(t.Context(), r.ID); !errors.Is(err, ErrAllocationChanged) {
		t.Fatal("verified replaced node")
	}
	agents.data[1].Generation--
	f.releasedDuringCheck = true
	if _, err := s.VerifyAllocation(t.Context(), r.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("accepted stale check after release")
	}
	f.saved.StageID = "another-attempt"
	if _, _, err := s.Allocate(t.Context(), a.ID); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("acknowledged a different attempt")
	}
}

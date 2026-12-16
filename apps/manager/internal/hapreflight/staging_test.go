package hapreflight

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func (*reservationFixture) ApplyHAWorkspace(context.Context, contracts.HAWorkspaceRequest) error {
	panic("unexpected workspace operation")
}

func (*reservationFixture) ApplyHATrust(context.Context, contracts.HATrustRequest) error {
	panic("unexpected certificate operation")
}

func (*reservationFixture) ApplyHAStage(context.Context, contracts.HAStageRequest) error {
	panic("read-only verification sent a staging request")
}

type stageFixture struct {
	reservationFixture
	attempt contracts.HAStage
	mu      sync.Mutex
	calls   map[string]int
	fail    string
	cancel  context.CancelFunc
}

func (f *stageFixture) BeginHAStage(_ context.Context, r contracts.HAReservation, a contracts.HAStage) error {
	if f.attempt.ID != "" || a.ReservationID != r.ID {
		return store.ErrHAConflict
	}
	f.attempt = a
	return nil
}

func (f *stageFixture) HAStages(context.Context) ([]contracts.HAStage, error) {
	return []contracts.HAStage{f.attempt}, nil
}

func (f *stageFixture) HAStage(ctx context.Context, id string) (contracts.HAStage, contracts.HAReservation, error) {
	if id != f.attempt.ID {
		return contracts.HAStage{}, contracts.HAReservation{}, store.ErrNotFound
	}
	return f.attempt, f.held, ctx.Err()
}

func (f *stageFixture) UpdateHAStage(ctx context.Context, before, after contracts.HAStage) error {
	if before != f.attempt || (f.fail == "commit" && after.State == "staged") {
		return store.ErrHAConflict
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.attempt = after
	return nil
}

func (f *stageFixture) ApplyHAStage(ctx context.Context, req contracts.HAStageRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := req.CheckedArtifact(time.Now()); err != nil {
		return err
	}
	if req.Action != "probe" && (req.AttemptID != f.attempt.ID || req.Prepare.ReservationID != f.held.ID) {
		panic("unrecorded attempt")
	}
	f.calls[req.Action+req.Prepare.Seat]++
	if req.Prepare.Seat == "B" {
		if req.Action == "stage" && f.cancel != nil {
			f.cancel()
		}
		if req.Action == "check" && f.fail == "concurrent-cleanup" {
			f.attempt.State = "discarding"
		}
		if req.Action == f.fail {
			return errors.New("private agent details")
		}
	}
	return ctx.Err()
}

func TestVerifyStageFencesCleanupAndNeverRewrites(t *testing.T) {
	s, f := reservedStage(t)
	a, err := s.Stage(t.Context(), f.held.ID)
	if err != nil {
		t.Fatal(err)
	}
	clear(f.calls)
	got, err := s.VerifyStage(t.Context(), a.ID)
	if err != nil || got != a || f.attempt != a {
		t.Fatalf("unexpected recheck: %v", err)
	}
	f.fail = "concurrent-cleanup"
	if stale, err := s.VerifyStage(t.Context(), a.ID); !errors.Is(err, ErrStageChanged) || stale.ID != "" {
		t.Fatal("files verified after cleanup had begun")
	}
	if _, err := s.VerifyStage(t.Context(), a.ID); !errors.Is(err, ErrStageChanged) {
		t.Fatal("accepted pending cleanup")
	}
	if len(f.calls) != 3 || f.calls["checkA"] != 2 || f.calls["checkB"] != 2 || f.calls["checkC"] != 2 {
		t.Fatal("recheck mutated remote state or contacted an ineligible attempt")
	}
}

func reservedStage(t *testing.T) (Reservations, *stageFixture) {
	t.Helper()
	checks, _, p := fixture()
	f := &stageFixture{calls: make(map[string]int)}
	s := Reservations{Store: f, Agent: f, Checks: checks}
	if _, err := s.Reserve(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	return s, f
}

func TestStageCompensation(t *testing.T) {
	for _, mode := range []string{"probe", "stage", "check", "commit", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			s, f := reservedStage(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.fail = mode
			if mode == "cancel" {
				f.cancel = cancel
			}
			if a, err := s.Stage(ctx, f.held.ID); !errors.Is(err, ErrStageFailed) || a.ID != "" {
				t.Fatalf("unexpected staging result %v %v", a.State, err)
			}
			if mode == "probe" {
				if f.attempt.ID != "" || len(f.calls) != 3 {
					t.Fatal("wrote despite failed capability probe")
				}
				return
			}
			if f.attempt.State != "discarded" {
				t.Fatalf("did not compensate %s", mode)
			}
			for _, m := range f.attempt.Members {
				if f.calls["discard"+m.Seat] != 1 {
					t.Fatal("skipped unknown outcome")
				}
			}
		})
	}
}

func TestStageReconcileAfterRestart(t *testing.T) {
	s, f := reservedStage(t)
	a, err := s.Stage(t.Context(), f.held.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Recovery needs neither the preflight service nor any project operation.
	restarted := Reservations{Store: f, Agent: f}
	if err := restarted.Reconcile(t.Context(), a.ExpiresAt.Add(-time.Second)); err != nil || f.attempt != a {
		t.Fatal("valid attempt discarded")
	}
	f.fail = "discard"
	if err := restarted.Reconcile(t.Context(), a.ExpiresAt); !errors.Is(err, ErrCleanupPending) || f.attempt.State != "discarding" {
		t.Fatal("lost incomplete cleanup")
	}
	f.fail = ""
	if err := restarted.Reconcile(t.Context(), a.ExpiresAt.Add(time.Minute)); err != nil || f.attempt.State != "discarded" {
		t.Fatal("cleanup not resumed")
	}
	if f.calls["discardA"] != 1 || f.calls["discardB"] != 2 || f.calls["discardC"] != 1 {
		t.Fatal("retried a completed seat")
	}
}

func TestStageReconcileInterruptedWrite(t *testing.T) {
	_, f := reservedStage(t)
	a, err := newStage(f.held)
	if err != nil {
		t.Fatal(err)
	}
	f.attempt = a
	restarted := Reservations{Store: f, Agent: f}
	if err := restarted.Reconcile(t.Context(), a.CreatedAt.Add(stageTimeout-1)); err != nil || len(f.calls) != 0 {
		t.Fatal("interrupted running attempt")
	}
	if err := restarted.Reconcile(t.Context(), a.CreatedAt.Add(stageTimeout)); err != nil || f.attempt.State != "discarded" || len(f.calls) != 3 {
		t.Fatal("abandoned attempt not cleaned")
	}
}

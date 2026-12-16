package hapreflight

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type StageStore interface {
	BeginHAStage(context.Context, contracts.HAReservation, contracts.HAStage) error
	HAStage(context.Context, string) (contracts.HAStage, contracts.HAReservation, error)
	HAStages(context.Context) ([]contracts.HAStage, error)
	UpdateHAStage(context.Context, contracts.HAStage, contracts.HAStage) error
}

var (
	ErrStageFailed    = errors.New("HA configuration staging failed")
	ErrStageChanged   = errors.New("HA configuration no longer verifiable")
	ErrCleanupPending = errors.New("HA configuration cleanup pending")
)

const stageTimeout = 45 * time.Second

func stageRequest(r contracts.HAReservation, a contracts.HAStage, i int, action string) contracts.HAStageRequest {
	return contracts.HAStageRequest{
		AttemptID: a.ID, Action: action, Prepare: preparation(r, i), SHA256: a.Members[i].SHA256,
		Replication: r.Plan.Replication, MaxConnections: r.Plan.Budget.MaxConnections,
		Restoring: r.Plan.SourceProjectID != "", Placements: placements(r.Plan),
	}
}

func newStage(r contracts.HAReservation) (contracts.HAStage, error) {
	var id [16]byte
	rand.Read(id[:])
	now := time.Now().UTC()
	a := contracts.HAStage{ID: hex.EncodeToString(id[:]), ReservationID: r.ID, State: "staging", CreatedAt: now, UpdatedAt: now, ExpiresAt: r.ExpiresAt}
	for i := range a.Members {
		req := stageRequest(r, a, i, "stage")
		data, err := req.Artifact()
		if err != nil {
			return contracts.HAStage{}, store.ErrHAConflict
		}
		hash := sha256.Sum256(data)
		a.Members[i] = contracts.HAStageMember{Seat: req.Prepare.Seat, NodeID: req.Prepare.NodeID, State: "pending", SHA256: hex.EncodeToString(hash[:])}
	}
	return a, nil
}

// Do not cancel the other seats on the first error. A lost response is
// ambiguous and rollback must cover even seats without an acknowledgement.
func (s Reservations) sendStage(ctx context.Context, r contracts.HAReservation, a contracts.HAStage, action string) [3]error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var result [3]error
	var wg sync.WaitGroup
	for i, m := range a.Members {
		if m.State != "discarded" {
			wg.Go(func() { result[i] = s.Agent.ApplyHAStage(ctx, stageRequest(r, a, i, action)) })
		}
	}
	wg.Wait()
	return result
}

func (s Reservations) saveStage(ctx context.Context, before, after contracts.HAStage) (contracts.HAStage, error) {
	after.UpdatedAt = time.Now().UTC()
	return after, s.Store.UpdateHAStage(ctx, before, after)
}

// Stage accepts only a reservation ID. Recompute the preview and check protocol
// support on every seat before persisting intent or sending any write.
func (s Reservations) Stage(ctx context.Context, id string) (contracts.HAStage, error) {
	var empty contracts.HAStage
	verification, err := s.Verify(ctx, id)
	if err != nil {
		return empty, err
	}
	if !verification.Verified || verification.DatabasePreview == nil {
		return empty, store.ErrHAConflict
	}
	r, err := s.Store.HAReservation(ctx, id)
	if err != nil {
		return empty, err
	}
	if !matches(r, verification.Report) {
		return empty, store.ErrHAConflict
	}
	r.Report = verification.Report
	select {
	case s.Checks.slots <- struct{}{}:
		defer func() { <-s.Checks.slots }()
	default:
		return empty, ErrBusy
	}
	ctx, cancel := context.WithDeadline(ctx, r.ExpiresAt)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, stageTimeout)
	defer stop()
	a, err := newStage(r)
	if err != nil {
		return empty, err
	}
	for _, err := range s.sendStage(ctx, r, a, "probe") {
		if errors.Is(err, nodes.ErrHAStageUnsupported) {
			return empty, nodes.ErrHAStageUnsupported
		}
		if err != nil {
			return empty, ErrStageFailed
		}
	}
	if err := s.Store.BeginHAStage(ctx, r, a); err != nil {
		return empty, err
	}
	out, err := s.writeStage(ctx, r, a)
	if err == nil {
		return out, nil
	}
	// The client may already be gone. The durable attempt is also picked up
	// by the background reconciler if this process dies during compensation.
	if cleanupErr := s.Discard(context.WithoutCancel(ctx), a.ID); cleanupErr != nil {
		return empty, ErrCleanupPending
	}
	return empty, ErrStageFailed
}

func (s Reservations) writeStage(ctx context.Context, r contracts.HAReservation, a contracts.HAStage) (contracts.HAStage, error) {
	for _, step := range []struct{ action, state string }{{"stage", "staged"}, {"check", "verified"}} {
		next := a
		for i, err := range s.sendStage(ctx, r, a, step.action) {
			if err != nil {
				return a, err
			}
			next.Members[i].State = step.state
		}
		var err error
		a, err = s.saveStage(ctx, a, next)
		if err != nil {
			return a, err
		}
	}
	if err := s.Store.CheckHAReservation(ctx, r); err != nil {
		return a, err
	}
	done := a
	done.State = "staged"
	return s.saveStage(ctx, a, done)
}

// VerifyStage re-reads all files without rewriting them, extending the
// reservation or treating a historical receipt as permission to start.
func (s Reservations) VerifyStage(ctx context.Context, id string) (contracts.HAStage, error) {
	a, r, err := s.Store.HAStage(ctx, id)
	if err != nil {
		return contracts.HAStage{}, err
	}
	if _, err := s.checkFiles(ctx, a, r); err != nil {
		return contracts.HAStage{}, err
	}
	return a, nil
}

// Keep the original immutable evidence separate from the live sample used
// for the final allocation transaction.
func (s Reservations) checkFiles(ctx context.Context, a contracts.HAStage, r contracts.HAReservation) (contracts.HAPreflightReport, error) {
	var empty contracts.HAPreflightReport
	if a.State != "staged" || !time.Now().Before(a.ExpiresAt) {
		return empty, ErrStageChanged
	}
	ctx, cancel := context.WithDeadline(ctx, a.ExpiresAt)
	defer cancel()
	live, err := s.Verify(ctx, r.ID)
	if err != nil {
		return empty, err
	}
	if !live.Verified || !matches(r, live.Report) {
		return empty, ErrStageChanged
	}
	select {
	case s.Checks.slots <- struct{}{}:
		defer func() { <-s.Checks.slots }()
	default:
		return empty, ErrBusy
	}
	for _, err := range s.sendStage(ctx, r, a, "check") {
		if err != nil {
			return empty, ErrStageChanged
		}
	}
	r.Report = live.Report
	if err := s.Store.CheckHAReservation(ctx, r); err != nil {
		return empty, err
	}
	// A cleanup may have overtaken any of the three network replies.
	current, _, err := s.Store.HAStage(ctx, a.ID)
	if err != nil {
		return empty, err
	}
	if current != a || ctx.Err() != nil || !time.Now().Before(a.ExpiresAt) {
		return empty, ErrStageChanged
	}
	return live.Report, nil
}

func (s Reservations) Discard(ctx context.Context, id string) error {
	return s.discard(ctx, id, nil)
}

func (s Reservations) discard(ctx context.Context, id string, observed *contracts.HAStage) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	a, r, err := s.Store.HAStage(ctx, id)
	if err != nil || a.State == "discarded" {
		return err
	}
	// A scheduled cleanup must never tear down a successful attempt that
	// finished between the list and this read. Subsequent changes are fenced
	// by the transactional compare-and-swap.
	if observed != nil && a != *observed {
		return nil
	}
	if a.State != "discarding" {
		next := a
		next.State = "discarding"
		a, err = s.saveStage(ctx, a, next)
		if err != nil {
			return err
		}
	}
	next := a
	complete := true
	for i, err := range s.sendStage(ctx, r, a, "discard") {
		if err != nil {
			complete = false
			continue
		}
		next.Members[i].State = "discarded"
	}
	if complete {
		next.State = "discarded"
	}
	if _, err := s.saveStage(ctx, a, next); err != nil {
		return err
	}
	if !complete {
		return ErrCleanupPending
	}
	return nil
}

// Reconcile never resumes a write. Give a live staging handler its entire
// deadline before treating the attempt as abandoned after a crash.
func (s Reservations) Reconcile(ctx context.Context, now time.Time) error {
	rows, err := s.Store.HAStages(ctx)
	if err != nil {
		return err
	}
	var result error
	for _, a := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.State == "discarding" || !now.Before(a.ExpiresAt) ||
			(a.State == "staging" && !now.Before(a.CreatedAt.Add(stageTimeout))) {
			if err := s.discard(ctx, a.ID, &a); err != nil {
				result = ErrCleanupPending
			}
		}
	}
	return result
}

func (s Reservations) RunCleanup(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := s.ReconcileSwitches(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("HA switch completion unconfirmed, leaving switch pending")
		}
		if err := s.Reconcile(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA configuration cleanup incomplete, will retry")
		}
		if err := s.ReconcileGateways(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA gateway shutdown incomplete, will retry")
		}
		if err := s.ReconcileApps(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA app shutdown incomplete, will retry")
		}
		if err := s.ReconcileWriters(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA writer shutdown incomplete, will retry")
		}
		if err := s.ReconcileStandbys(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA standby shutdown incomplete, will retry")
		}
		if err := s.ReconcilePrimaries(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA Patroni shutdown incomplete, will retry")
		}
		if err := s.ReconcileDCS(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA etcd shutdown incomplete, will retry")
		}
		if err := s.ReconcileShutdowns(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("HA group shutdown incomplete, will retry")
		}
		if err := s.ReconcilePurges(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("HA data deletion incomplete, will retry")
		}
		if err := s.ReconcileWorkspaces(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA workspace cleanup incomplete, will retry")
		}
		if err := s.ReconcileTrust(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("HA certificate cleanup incomplete, will retry")
		}
		if s.AutoPrepareTrust {
			if err := s.prepareDueTrust(ctx, time.Now()); err != nil && ctx.Err() == nil {
				slog.Warn("HA certificate candidate preparation incomplete, will retry")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

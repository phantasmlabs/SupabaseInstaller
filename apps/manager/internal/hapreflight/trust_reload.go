package hapreflight

import (
	"context"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hatruststore"
)

var (
	ErrTrustReload   = errors.New("candidate reload not confirmed")
	ErrTrustRollback = errors.New("previous certificate state not confirmed")
)

// TrustTrial is a dedicated isolated runtime. The caller owns its exclusive
// lifetime. Reload must be idempotent even after losing a reply. Verify must
// check all three identities and exercise fresh peer, client and SQL handshakes
// without session resumption. No method may mutate production listeners.
type TrustTrial interface {
	Reload(context.Context, contracts.HATrustRotationRequest, hatruststore.ReloadPhase) error
	Verify(context.Context, [3]contracts.HATrustRotationRequest, [3]hatruststore.ReloadPhase) error
}

type TrustTrialReport struct {
	VerifiedSteps int
	RevertedSteps int
	Restored      bool
}

// RehearseTrustRotation walks a complete rotation and reverses it. Three
// seats must accept both roots before changing any leaf. No old root can be
// dropped before the last leaf changes. Reversing the order preserves both
// invariants on the way back, including after an ambiguous reload response.
func (s Reservations) RehearseTrustRotation(ctx context.Context, currentID, nextID string, trial TrustTrial) (TrustTrialReport, error) {
	var report TrustTrialReport
	if trial == nil || ctx.Err() != nil {
		return report, ErrTrustChanged
	}
	ctx, cancel := context.WithTimeout(ctx, trustTimeout)
	defer cancel()
	r, err := s.VerifyTrustRotation(ctx, currentID)
	if err != nil {
		return report, err
	}
	if r.Next.ID != nextID {
		return report, ErrTrustChanged
	}
	current, err := s.Store.HATrust(ctx, currentID)
	if err != nil {
		return report, err
	}
	server, err := s.Store.HAServer(ctx, current.ServerID)
	if err != nil {
		return report, err
	}
	var pairs [3]contracts.HATrustRotationRequest
	for i, m := range server.Members {
		q := contracts.HATrustRotationRequest{Current: trustRequest(current, server, i, "check"), Next: trustRequest(r.Next, server, i, "check"), Action: "check", Digest: r.Digests[i]}
		if q.Current.NodeID != m.NodeID || q.Current.Seat != m.Seat || !q.ValidAt(time.Now()) {
			return report, ErrTrustChanged
		}
		pairs[i] = q
	}
	pinned := func(ctx context.Context) bool {
		observed, e := s.VerifyTrustRotation(ctx, currentID)
		return e == nil && observed == r && ctx.Err() == nil
	}
	return runTrustTrial(ctx, trial, pairs, pinned)
}

func runTrustTrial(ctx context.Context, trial TrustTrial, pairs [3]contracts.HATrustRotationRequest, pinned func(context.Context) bool) (report TrustTrialReport, err error) {
	phases := [3]hatruststore.ReloadPhase{hatruststore.CurrentOnly, hatruststore.CurrentOnly, hatruststore.CurrentOnly}
	type change struct {
		seat   int
		before hatruststore.ReloadPhase
	}
	var undo []change
	if trial.Verify(ctx, pairs, phases) != nil || ctx.Err() != nil {
		return report, ErrTrustReload
	}
	defer func() {
		if len(undo) == 0 {
			return
		}
		restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), trustTimeout)
		defer cancel()
		for i := len(undo) - 1; i >= 0; i-- {
			step := undo[i]
			phases[step.seat] = step.before
			// A lost acknowledgement is recoverable only with positive verification.
			// Stop at the first uncertain reversal rather than risk splitting trust.
			if restore.Err() != nil {
				err = errors.Join(err, ErrTrustRollback)
				return
			}
			_ = trial.Reload(restore, pairs[step.seat], step.before)
			if trial.Verify(restore, pairs, phases) != nil || restore.Err() != nil {
				err = errors.Join(err, ErrTrustRollback)
				return
			}
			report.RevertedSteps++
		}
		report.Restored = true
	}()
	for _, phase := range []hatruststore.ReloadPhase{hatruststore.CurrentOverlap, hatruststore.NextOverlap, hatruststore.NextOnly} {
		for i, q := range pairs {
			if ctx.Err() != nil || !pinned(ctx) {
				return report, ErrTrustChanged
			}
			undo = append(undo, change{i, phases[i]})
			phases[i] = phase
			if trial.Reload(ctx, q, phase) != nil || trial.Verify(ctx, pairs, phases) != nil || ctx.Err() != nil {
				return report, ErrTrustReload
			}
			report.VerifiedSteps++
		}
	}
	if !pinned(ctx) {
		return report, ErrTrustChanged
	}
	return report, nil
}

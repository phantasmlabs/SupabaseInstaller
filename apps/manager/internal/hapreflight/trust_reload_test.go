package hapreflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hatruststore"
)

func TestRotationRehearsalTLS(t *testing.T) {
	f := &rotationFixture{trustFixture: newTrustFixture(t), root: t.TempDir()}
	op, files, wipe, err := issueTrust(f.server, time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer wipe()
	for i, set := range files {
		q := trustRequest(op, f.server, i, "install")
		q.Files = set
		if err := f.ApplyHATrust(t.Context(), q); err != nil {
			t.Fatal(err)
		}
		op.Members[i].State = "verified"
	}
	op.State = "installed"
	f.op = op
	s := Reservations{Store: f, Agent: f}
	r, _, err := s.PrepareTrustRotation(t.Context(), op.ID)
	if err != nil {
		t.Fatal(err)
	}
	trial := hatruststore.NewLocalTrial(f.root)
	defer trial.Close()
	if _, err := s.RehearseTrustRotation(t.Context(), op.ID, op.ID, trial); !errors.Is(err, ErrTrustChanged) {
		t.Fatal("accepted unpaired identity", err)
	}
	got, err := s.RehearseTrustRotation(t.Context(), op.ID, r.Next.ID, trial)
	if err != nil || got != (TrustTrialReport{VerifiedSteps: 9, RevertedSteps: 9, Restored: true}) {
		t.Fatal(got, err)
	}
	if f.op != op || f.candidate != r {
		t.Fatal("altered installed receipt")
	}
}

type trialFault struct {
	state         [3]hatruststore.ReloadPhase
	calls, fail   int
	stop          context.CancelFunc
	cannotRestore bool
}

func (f *trialFault) Reload(ctx context.Context, q contracts.HATrustRotationRequest, phase hatruststore.ReloadPhase) error {
	f.calls++
	if ctx.Err() != nil || f.cannotRestore && f.calls > f.fail {
		return ErrTrustFailed
	}
	f.state[q.Current.Seat[0]-'A'] = phase
	if f.calls == f.fail {
		if f.stop != nil {
			f.stop()
		}
		return ErrTrustFailed
	}
	return nil
}
func (f *trialFault) Verify(ctx context.Context, _ [3]contracts.HATrustRotationRequest, state [3]hatruststore.ReloadPhase) error {
	if f.state != state {
		return ErrTrustChanged
	}
	old, newLeaf, oldRoot, newRoot := false, false, false, false
	for _, s := range state {
		oldRoot = oldRoot || s == hatruststore.CurrentOnly
		newRoot = newRoot || s == hatruststore.NextOnly
		old = old || s == hatruststore.CurrentOnly || s == hatruststore.CurrentOverlap
		newLeaf = newLeaf || s == hatruststore.NextOnly || s == hatruststore.NextOverlap
	}
	if old && newRoot || newLeaf && oldRoot {
		return ErrTrustChanged
	}
	return ctx.Err()
}
func TestTrialReversal(t *testing.T) {
	var pairs [3]contracts.HATrustRotationRequest
	var start [3]hatruststore.ReloadPhase
	for i := range pairs {
		pairs[i].Current.Seat = string(rune('A' + i))
		start[i] = hatruststore.CurrentOnly
	}
	for step := 1; step <= 9; step++ {
		ctx, cancel := context.WithCancel(t.Context())
		f := &trialFault{state: start, fail: step, stop: cancel}
		report, err := runTrustTrial(ctx, f, pairs, func(context.Context) bool { return true })
		cancel()
		if !errors.Is(err, ErrTrustReload) || !report.Restored || report.RevertedSteps != step || f.state != start || f.calls != step*2 {
			t.Fatal(step, report, err)
		}
	}
	f := &trialFault{state: start, fail: 6, cannotRestore: true}
	r, err := runTrustTrial(t.Context(), f, pairs, func(context.Context) bool { return true })
	if !errors.Is(err, ErrTrustRollback) || r.Restored || f.calls != 7 {
		t.Fatal("unsafe trust narrowing", r, err)
	}
	f = &trialFault{state: start}
	r, err = runTrustTrial(t.Context(), f, pairs, func(context.Context) bool { return f.calls < 4 })
	if !errors.Is(err, ErrTrustChanged) || !r.Restored || r.VerifiedSteps != 4 || f.state != start {
		t.Fatal("stale pins", r, err)
	}
}

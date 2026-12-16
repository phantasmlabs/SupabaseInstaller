package hapreflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hatruststore"
)

type rotationFixture struct {
	*trustFixture
	root      string
	candidate contracts.HATrustRotation
	fail      bool
}

func (f *rotationFixture) HATrust(_ context.Context, id string) (contracts.HATrust, error) {
	if id != f.op.ID {
		return contracts.HATrust{}, store.ErrNotFound
	}
	return f.op, nil
}
func (f *rotationFixture) HATrustRotations(context.Context) ([]contracts.HATrustRotation, error) {
	if f.candidate.Next.ID == "" || f.candidate.Next.State == "removed" {
		return nil, nil
	}
	return []contracts.HATrustRotation{f.candidate}, nil
}
func (f *rotationFixture) HATrustRotation(_ context.Context, id string) (contracts.HATrustRotation, error) {
	if id != f.candidate.Next.ID {
		return contracts.HATrustRotation{}, store.ErrNotFound
	}
	return f.candidate, nil
}
func (f *rotationFixture) BeginHATrustRotation(_ context.Context, r contracts.HATrustRotation) error {
	if f.candidate.Next.ID != "" {
		return store.ErrHAConflict
	}
	f.candidate = r
	return nil
}
func (f *rotationFixture) UpdateHATrustRotation(_ context.Context, b, a contracts.HATrustRotation) error {
	if b != f.candidate {
		return store.ErrHAConflict
	}
	f.candidate = a
	return nil
}
func (f *rotationFixture) ApplyHATrust(ctx context.Context, r contracts.HATrustRequest) error {
	return hatruststore.Apply(ctx, f.root, r)
}
func (f *rotationFixture) StageRotation(ctx context.Context, a, b contracts.HATrustRequest) (string, error) {
	pin, err := hatruststore.StageRotation(ctx, f.root, a, b)
	if a.Seat == "B" && f.fail {
		return "", ErrTrustFailed
	}
	return pin, err
}
func (f *rotationFixture) CheckRotation(ctx context.Context, a, b contracts.HATrustRequest, d string) error {
	_, err := hatruststore.CheckRotation(ctx, f.root, a, b, d)
	return err
}

func TestRotationResumesAfterStageReplyLoss(t *testing.T) {
	f := &rotationFixture{trustFixture: newTrustFixture(t), root: t.TempDir(), fail: true}
	op, files, wipe, err := issueTrust(f.server, time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer wipe()
	ctx := t.Context()
	for i, set := range files {
		req := trustRequest(op, f.server, i, "install")
		req.Files = set
		if err = f.ApplyHATrust(ctx, req); err != nil {
			t.Fatal(err)
		}
		op.Members[i].State = "verified"
	}
	op.State = "installed"
	f.op = op
	s := Reservations{Store: f, Agent: f}
	if _, _, err = s.PrepareTrustRotation(ctx, op.ID); err == nil || f.candidate.Next.State != "installed" {
		t.Fatal("missing incomplete receipt", err)
	}
	id := f.candidate.Next.ID
	f.fail = false
	if _, err = s.VerifyTrustRotation(ctx, op.ID); err == nil {
		t.Fatal("read-only check created pins")
	}
	r, created, err := s.PrepareTrustRotation(ctx, op.ID)
	if err != nil || created || r.Next.ID != id || r.Digests[2] == "" {
		t.Fatal("lost installation", err)
	}
	if got, err := s.VerifyTrustRotation(ctx, op.ID); err != nil || got != r {
		t.Fatal("verify", err)
	}
	if err := s.RemoveTrustRotation(ctx, "wrong", id); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("wrong pair", err)
	}
	if err := s.RemoveTrustRotation(ctx, op.ID, id); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveTrustRotation(ctx, op.ID, id); err != nil {
		t.Fatal(err)
	}
	for i := range op.Members {
		if err := f.ApplyHATrust(ctx, trustRequest(op, f.server, i, "check")); err != nil {
			t.Fatal("changed active trust")
		}
		if err := f.ApplyHATrust(ctx, trustRequest(r.Next, f.server, i, "check")); err == nil {
			t.Fatal("left candidate installed")
		}
	}
}

func TestAbandonedCandidateReconciled(t *testing.T) {
	f := &rotationFixture{trustFixture: newTrustFixture(t), root: t.TempDir()}
	f.op.State = "installed"
	op, _, wipe, err := issueTrust(f.server, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer wipe()
	f.candidate = contracts.HATrustRotation{CurrentID: f.op.ID, Next: op}
	s := Reservations{Store: f, Agent: f}
	deadline := op.CreatedAt.Add(trustTimeout)
	if err := s.ReconcileTrust(t.Context(), deadline.Add(-time.Second)); err != nil || f.candidate.Next.State != "installing" {
		t.Fatal("live installation interrupted", err)
	}
	if err := s.ReconcileTrust(t.Context(), deadline); err != nil || f.candidate.Next.State != "removed" || f.op.State != "installed" {
		t.Fatal("failed to reconcile abandoned installation", err)
	}
}

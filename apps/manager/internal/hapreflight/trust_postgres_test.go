package hapreflight

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/nodeapi"
)

type sqlRotationFixture struct {
	*rotationFixture
	checkpoint store.PostgresCheckpoint
	phases     [3]hatruststore.ReloadPhase
	hashes     [3]string
	calls      string
}

func (f *sqlRotationFixture) PostgresCheckpoint(context.Context, string) (store.PostgresCheckpoint, error) {
	return f.checkpoint, nil
}
func (f *sqlRotationFixture) ClaimPostgresReload(_ context.Context, pair contracts.HATrustRotation, p store.PostgresCheckpoint, d int) (store.PostgresCheckpoint, error) {
	if f.candidate != pair || p != f.checkpoint || p.Pending != 0 && p.Pending != d {
		return p, store.ErrHAConflict
	}
	p.Pending = d
	p.Revision++
	f.checkpoint = p
	return p, nil
}
func (f *sqlRotationFixture) FinishPostgresReload(_ context.Context, id string, p store.PostgresCheckpoint, ok bool) error {
	if p != f.checkpoint || id != f.candidate.Next.ID {
		return store.ErrHAConflict
	}
	if ok {
		p.Verified += p.Pending
		p.Pending = 0
	}
	p.Revision++
	f.checkpoint = p
	return nil
}
func (f *sqlRotationFixture) ReloadPostgresSeat(_ context.Context, q nodeapi.PostgresReloadRequest) error {
	i := int(q.Pair.Current.Seat[0] - 'A')
	body, _ := json.Marshal(q)
	if fmt.Sprintf("%x", sha256.Sum256(body)) != f.hashes[i] || q.Pair.Digest != f.candidate.Digests[i] || f.phases[i] != q.From && f.phases[i] != q.To {
		return ErrTrustChanged
	}
	f.phases[i] = q.To
	f.calls += q.Pair.Current.Seat
	if len(f.calls) == 5 {
		return ErrTrustReload
	}
	return nil
}
func TestPostgresPhaseResume(t *testing.T) {
	ctx := t.Context()
	f := &sqlRotationFixture{rotationFixture: &rotationFixture{trustFixture: newTrustFixture(t), root: t.TempDir()}}
	op, files, wipe, err := issueTrust(f.server, time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer wipe()
	for i, set := range files {
		q := trustRequest(op, f.server, i, "install")
		q.Files = set
		if err := f.ApplyHATrust(ctx, q); err != nil {
			t.Fatal(err)
		}
		op.Members[i].State = "verified"
		f.phases[i] = hatruststore.CurrentOnly
	}
	op.State = "installed"
	f.op = op
	s := Reservations{Store: f, Agent: f}
	r, _, err := s.PrepareTrustRotation(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan := func(goal int) PostgresReloadPlan {
		p, e := s.PlanPostgresReload(ctx, op.ID, r.Next.ID, goal)
		if e != nil {
			t.Fatal(e)
		}
		f.hashes = p.SHA256
		return p
	}
	if _, err := s.PlanPostgresReload(ctx, op.ID, r.Next.ID, 6); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("skipped dual roots", err)
	}
	joint, err := s.PlanJointReload(ctx, op.ID, r.Next.ID, 3)
	if err != nil || !joint.Checkpoint.Joint || joint.SHA256 == plan(3).SHA256 {
		t.Fatal("joint hashes missing", err)
	}
	bad := plan(3)
	bad.SHA256[1] = ""
	if err := s.ApplyPostgresReload(ctx, bad); !errors.Is(err, ErrTrustChanged) || f.calls != "" {
		t.Fatal("accepted altered plan", err)
	}
	if err := s.ApplyPostgresReload(ctx, plan(3)); err != nil || f.calls != "ABC" {
		t.Fatal(f.calls, err)
	}
	if _, err := s.PlanJointReload(ctx, op.ID, r.Next.ID, 6); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("mixed SQL and joint reloads")
	}
	leaf := plan(6)
	if err := s.ApplyPostgresReload(ctx, leaf); !errors.Is(err, ErrTrustReload) || f.calls != "ABCAB" || f.checkpoint.Verified != 4 {
		t.Fatal(f.calls, err)
	}
	if _, err := s.PlanPostgresReload(ctx, op.ID, r.Next.ID, 3); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("ambiguous rollback", err)
	}
	if err := s.ApplyPostgresReload(ctx, leaf); !errors.Is(err, ErrTrustChanged) {
		t.Fatal("stale review", err)
	}
	resume := plan(6)
	if resume.SHA256[0] != "" || resume.SHA256[1] != leaf.SHA256[1] {
		t.Fatal("changed retry")
	}
	if err := s.ApplyPostgresReload(ctx, resume); err != nil {
		t.Fatal(err)
	}
	for _, goal := range []int{9, 9, 6, 3, 0} {
		if err := s.ApplyPostgresReload(ctx, plan(goal)); err != nil {
			t.Fatal(goal, err)
		}
	}
	if f.calls != "ABCABBCABCCBACBACBA" || f.checkpoint.Verified != 0 {
		t.Fatal(f.calls, f.checkpoint)
	}
	for _, p := range f.phases {
		if p != hatruststore.CurrentOnly {
			t.Fatal("not restored")
		}
	}
}

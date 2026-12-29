package store

import (
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

func TestHAPasswordMaintenanceAndRollback(t *testing.T) {
	ctx := t.Context()
	s, p, b, c := startingStandbys(t)
	for _, v := range []contracts.HAStandby{b, c} {
		next := v
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if err := s.UpdateHAStandby(ctx, v, next); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.HoldHA(ctx, p.ServerID, p.DCSID); err != nil {
		t.Fatal(err)
	}
	holds, e := s.HAMaintenance(ctx)
	if e != nil {
		t.Fatal(e)
	}
	j := HAShutdown{p.ServerID, holds[p.ServerID], p.DCSID}
	candidate := testServerEnvelope()
	candidate.Ciphertext = append(candidate.Ciphertext, 'X')
	calls := 0
	generate := func(contracts.HAServer, secrets.Envelope) (secrets.Envelope, error) { calls++; return candidate, nil }
	pin := strings.Repeat("a", 64)
	attempt := func(reverse bool) (HAPasswordRotation, error) {
		return s.BeginHAPassword(ctx, j, pin, reverse, generate)
	}
	if _, err := attempt(true); err == nil {
		t.Fatal("rolled back absent rotation")
	}
	r, err := attempt(false)
	if err != nil || r.Phase != "applying" || r.System != p.SystemID {
		t.Fatal(err, r.Phase)
	}
	if _, e := s.HAServerEnvelope(ctx, r.ServerIdentity); e == nil {
		t.Fatal("exposed ambiguous password")
	}
	requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
	requireHAConflict(t, s.RequestHAShutdown(ctx, j))
	if _, e := s.BeginHAPassword(ctx, j, strings.Repeat("b", 64), false, generate); e == nil {
		t.Fatal("changed endpoints")
	}
	replacement := strings.Repeat("b", 64)
	requireHAConflict(t, s.RebindHAPassword(ctx, j, strings.Repeat("c", 64), replacement))
	if err := s.RebindHAPassword(ctx, j, pin, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := attempt(false); err == nil {
		t.Fatal("old configuration accepted")
	}
	if err := s.RebindHAPassword(ctx, j, replacement, pin); err != nil {
		t.Fatal(err)
	}
	again, err := attempt(false)
	if err != nil || calls != 1 || !samePasswordEnvelope(again.Next, candidate) {
		t.Fatal("regenerated password", err)
	}
	if err := s.FinishHAPassword(ctx, r); err != nil {
		t.Fatal(err)
	}
	current, err := s.HAServerEnvelope(ctx, r.ServerIdentity)
	if err != nil || !samePasswordEnvelope(current, candidate) {
		t.Fatal("did not commit", err)
	}
	rollback, err := attempt(true)
	if err != nil || rollback.Phase != "rolling_back" {
		t.Fatal(err)
	}
	if err := s.FinishHAPassword(ctx, r); err == nil {
		t.Fatal("accepted stale response")
	}
	if err := s.FinishHAPassword(ctx, rollback); err != nil {
		t.Fatal(err)
	}
	current, err = s.HAServerEnvelope(ctx, r.ServerIdentity)
	if err != nil || !samePasswordEnvelope(current, r.Old) {
		t.Fatal("did not restore", err)
	}
	if _, err := attempt(false); err == nil {
		t.Fatal("reapplied stale command")
	}
	if err := s.ReleaseHAHold(ctx, j.Server, j.Hold); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB().QueryRow("SELECT count(*) FROM ha_password_rotations").Scan(&count); err != nil || count != 0 {
		t.Fatal("retained stale credential", err)
	}
}

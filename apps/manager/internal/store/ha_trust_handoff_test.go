package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func TestHATrustHandoffOnLastOldGenerationReceipt(t *testing.T) {
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	file := filepath.Join(t.TempDir(), "handoff.db")
	s, e := Open(file)
	must(e)
	defer func() { s.Close() }()
	d, trust, _ := readyDCS(t, s)
	seed, run := readySeed(t, s, d)
	must(s.BeginHASeed(ctx, seed))
	initialized := seed
	initialized.State, initialized.SystemID, initialized.UpdatedAt = "initialized", "12345", time.Now().UTC()
	must(s.CompleteHASeed(ctx, seed, initialized))
	server, e := s.HAServer(ctx, d.ServerID)
	must(e)
	var raw []byte
	must(s.db.QueryRowContext(ctx, "SELECT fresh_report_json FROM ha_trusts WHERE id=?", trust.ID).Scan(&raw))
	var report contracts.HAPreflightReport
	must(json.Unmarshal(raw, &report))
	r := contracts.HATrustRotation{CurrentID: trust.ID, Next: trust}
	r.Next.ID = strings.Repeat("e", 32)
	r.Next.CreatedAt = time.Now().UTC()
	r.Next = trustTransition(r.Next, "installing", "pending")
	r.Next.ExpiresAt = trust.ExpiresAt.Add(time.Hour)
	must(s.BeginHATrustRotation(ctx, r))
	staged := r
	staged.Next = trustTransition(r.Next, "installed", "verified")
	must(s.UpdateHATrustRotation(ctx, r, staged))
	pair := staged
	pair.Digests = [3]string{strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)}
	must(s.UpdateHATrustRotation(ctx, staged, pair))
	must(s.HoldHA(ctx, d.ServerID, d.ID))
	holds, e := s.HAMaintenance(ctx)
	must(e)
	j := HAShutdown{Server: d.ServerID, Hold: holds[d.ServerID], Run: d.ID}
	must(s.RequestHAShutdown(ctx, j))
	requireHAConflict(t, s.BeginHATrustHandoff(ctx, j, pair, server, report))
	stopping := dcsTransition(run, "stopping", "")
	must(s.UpdateHADCS(ctx, run, stopping))
	must(s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")))
	requireHAConflict(t, s.BeginHATrustHandoff(ctx, j, staged, server, report))
	must(s.BeginHATrustHandoff(ctx, j, pair, server, report))
	requireHAConflict(t, s.RequestHATrustRevocation(ctx, j, trust.ID, pair.Next.ID))
	rm := pair
	rm.Next = trustTransition(pair.Next, "removing", "")
	requireHAConflict(t, s.UpdateHATrustRotation(ctx, pair, rm))
	kind, id, e := s.NextHAShutdown(ctx, j)
	must(e)
	if kind != "trust" || id != trust.ID {
		t.Fatal(kind, id)
	}
	old := moveTrust(t, s, trust, "removing", "")
	partial := old
	partial.Members[0].State = "removed"
	must(s.UpdateHATrust(ctx, old, partial))
	must(s.Close())
	s, e = Open(file)
	must(e)
	if ok, e := s.HATrustHandoff(ctx, j, trust.ID, pair.Next.ID); e != nil || !ok {
		t.Fatal(ok, e)
	}
	requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
	rows, e := s.HATrusts(ctx)
	must(e)
	if len(rows) != 1 || rows[0] != partial {
		t.Fatal(rows)
	}
	moveTrust(t, s, partial, "removed", "removed")
	rows, e = s.HATrusts(ctx)
	must(e)
	if len(rows) != 1 || rows[0] != pair.Next {
		t.Fatal(rows)
	}
	if pending, e := s.HATrustRotations(ctx); e != nil || len(pending) != 0 {
		t.Fatal(pending, e)
	}
	must(s.ReleaseHAHold(ctx, j.Server, j.Hold))
	replacement := d
	replacement.ID = strings.Repeat("9", 32)
	replacement.CreatedAt = time.Now().UTC()
	replacement.UpdatedAt = replacement.CreatedAt
	requireHAConflict(t, s.BeginHADCS(ctx, replacement))
	replacement.TrustID = pair.Next.ID
	must(s.BeginHADCS(ctx, replacement))
	must(s.UpdateHADCS(ctx, replacement, dcsTransition(replacement, "running", "started")))
	if got, e := s.HASeed(ctx, j.Server); e != nil || got != initialized {
		t.Fatal("seed replaced", got, e)
	}
	if ok, e := s.HATrustHandoff(ctx, j, trust.ID, pair.Next.ID); e != nil || ok {
		t.Fatal(ok, e)
	}
}

func TestJointTrustHandoffRequiresNineJointReceipts(t *testing.T) {
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	file := filepath.Join(t.TempDir(), "joint.db")
	s, e := Open(file)
	must(e)
	defer func() { s.Close() }()
	server, report, cur := readyTrust(t, s)
	must(s.BeginHATrust(ctx, server, report, cur))
	cur = moveTrust(t, s, cur, "installed", "verified")
	r := contracts.HATrustRotation{CurrentID: cur.ID, Next: cur}
	r.Next.ID = strings.Repeat("e", 32)
	r.Next.CreatedAt = time.Now().UTC()
	r.Next = trustTransition(r.Next, "installing", "pending")
	r.Next.ExpiresAt = cur.ExpiresAt.Add(time.Hour)
	must(s.BeginHATrustRotation(ctx, r))
	staged := r
	staged.Next = trustTransition(r.Next, "installed", "verified")
	must(s.UpdateHATrustRotation(ctx, r, staged))
	pair := staged
	pair.Digests = [3]string{strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)}
	must(s.UpdateHATrustRotation(ctx, staged, pair))
	next := pair.Next.ID
	step := func(joint bool, dir int) PostgresCheckpoint {
		t.Helper()
		p, e := s.PostgresCheckpoint(ctx, next)
		must(e)
		p.Joint = joint
		c, e := s.ClaimPostgresReload(ctx, pair, p, dir)
		must(e)
		return c
	}
	for range 9 {
		must(s.FinishPostgresReload(ctx, next, step(false, 1), true))
	}
	requireHAConflict(t, s.BeginJointTrustHandoff(ctx, pair))
	for range 9 {
		must(s.FinishPostgresReload(ctx, next, step(false, -1), true))
	}
	for i := 0; i < 9; i++ {
		c := step(true, 1)
		requireHAConflict(t, s.BeginJointTrustHandoff(ctx, pair))
		must(s.FinishPostgresReload(ctx, next, c, true))
		p, e := s.PostgresCheckpoint(ctx, next)
		must(e)
		if !p.Joint {
			t.Fatal("lost joint mode")
		}
		p.Joint = false
		_, e = s.ClaimPostgresReload(ctx, pair, p, -1)
		requireHAConflict(t, e)
	}
	pinned, e := s.TrustPinnedByReload(ctx, cur.ID)
	must(e)
	if !pinned {
		t.Fatal("unprotected joint reload")
	}
	removing := pair
	removing.Next = trustTransition(pair.Next, "removing", "")
	requireHAConflict(t, s.UpdateHATrustRotation(ctx, pair, removing))
	must(s.BeginJointTrustHandoff(ctx, pair))
	must(s.Close())
	s, e = Open(file)
	must(e)
	if ok, e := s.JointTrustHandoff(ctx, cur.ID, next); e != nil || !ok {
		t.Fatal(ok, e)
	}
	retiring, e := s.HATrust(ctx, cur.ID)
	must(e)
	if retiring.State != "removing" {
		t.Fatal("missing old receipt journal")
	}
	moveTrust(t, s, retiring, "removed", "removed")
	active, e := s.HATrust(ctx, next)
	must(e)
	if ids, e := s.DueHATrustCandidates(ctx, active.ExpiresAt.Add(-time.Hour)); e != nil || len(ids) != 1 || ids[0] != active.ID {
		t.Fatal("dedicated next renewal lost", ids, e)
	}
	if active != pair.Next {
		t.Fatal("active deployment differs from verified candidate")
	}
	if pinned, e := s.TrustPinnedByReload(ctx, next); e != nil || !pinned {
		t.Fatal("missing serving protection", e)
	}
}

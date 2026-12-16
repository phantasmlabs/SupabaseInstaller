package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestTrustRotationRestartAndCAS(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "rotation.db")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	server, report, cur := readyTrust(t, s)
	if err := s.BeginHATrust(ctx, server, report, cur); err != nil {
		t.Fatal(err)
	}
	cur = moveTrust(t, s, cur, "installed", "verified")
	now := time.Now().UTC()
	a := contracts.HATrustRotation{CurrentID: cur.ID, Next: cur}
	a.Next.ID = strings.Repeat("a", 32)
	a.Next.CreatedAt, a.Next.UpdatedAt = now, now
	a.Next = trustTransition(a.Next, "installing", "pending")
	a.Next.ExpiresAt = cur.ExpiresAt.Add(time.Hour)
	if err := s.BeginHATrustRotation(ctx, a); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.BeginHATrustRotation(ctx, a))
	requireHAConflict(t, s.UpdateHATrust(ctx, cur, trustTransition(cur, "removing", "")))
	b := a
	b.Next = trustTransition(b.Next, "installed", "verified")
	if err := s.UpdateHATrustRotation(ctx, a, b); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.UpdateHATrustRotation(ctx, a, b))
	pinned := b
	pinned.Digests = [3]string{strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)}
	if err := s.UpdateHATrustRotation(ctx, b, pinned); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	if rows, err := s.HATrustRotations(ctx); err != nil || len(rows) != 1 || rows[0] != pinned {
		t.Fatal(rows, err)
	}
	if rows, err := s.HATrusts(ctx); err != nil || len(rows) != 1 || rows[0] != cur {
		t.Fatal("serving identity changed")
	}
	replacement := pinned
	replacement.Digests[1] = replacement.Digests[0]
	requireHAConflict(t, s.UpdateHATrustRotation(ctx, pinned, replacement))
	removing := pinned
	removing.Next = trustTransition(removing.Next, "removing", "")
	if err := s.UpdateHATrustRotation(ctx, pinned, removing); err != nil {
		t.Fatal(err)
	}
	removed := removing
	removed.Next = trustTransition(removed.Next, "removed", "removed")
	if err := s.UpdateHATrustRotation(ctx, removing, removed); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.BeginHATrustRotation(ctx, a))
	if rows, err := s.HATrustRotations(ctx); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	moveTrust(t, s, cur, "removing", "")
}

func TestServingTrustRenewalAndPairRevocation(t *testing.T) {
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	file := filepath.Join(t.TempDir(), "pair.db")
	s, e := Open(file)
	must(e)
	defer func() { s.Close() }()
	d, trust, _ := readyDCS(t, s)
	_, run := readySeed(t, s, d)
	due := func(now time.Time, want bool) {
		t.Helper()
		ids, e := s.DueHATrustCandidates(ctx, now)
		must(e)
		if want && (len(ids) != 1 || ids[0] != trust.ID) || !want && len(ids) != 0 {
			t.Fatal(now, ids)
		}
	}
	at := trust.ExpiresAt.Add(-6 * time.Hour)
	due(at.Add(-1), false)
	due(at, true)
	due(trust.ExpiresAt, false)
	r := contracts.HATrustRotation{CurrentID: trust.ID, Next: trust}
	r.Next.ID = strings.Repeat("e", 32)
	r.Next.CreatedAt = time.Now().UTC()
	r.Next = trustTransition(r.Next, "installing", "pending")
	r.Next.ExpiresAt = trust.ExpiresAt.Add(time.Hour)
	must(s.BeginHATrustRotation(ctx, r))
	due(at, false)
	installed := r
	installed.Next = trustTransition(r.Next, "installed", "verified")
	must(s.UpdateHATrustRotation(ctx, r, installed))
	due(at, true)
	pinned := installed
	pinned.Digests = [3]string{strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)}
	must(s.UpdateHATrustRotation(ctx, installed, pinned))
	due(at, false)
	must(s.HoldHA(ctx, d.ServerID, d.ID))
	holds, e := s.HAMaintenance(ctx)
	must(e)
	j := HAShutdown{Server: d.ServerID, Hold: holds[d.ServerID], Run: d.ID}
	requireHAConflict(t, s.RequestHARuntimeCleanup(ctx, j))
	requireHAConflict(t, s.RequestHATrustRevocation(ctx, j, trust.ID, d.ID))
	requireHAConflict(t, s.RequestHATrustRevocation(ctx, j, d.ID, r.Next.ID))
	_, e = s.db.ExecContext(ctx, "INSERT INTO ha_postgres_rotations(next_id,pending) VALUES(?,1)", r.Next.ID)
	must(e)
	requireHAConflict(t, s.RequestHATrustRevocation(ctx, j, trust.ID, r.Next.ID))
	_, e = s.db.ExecContext(ctx, "UPDATE ha_postgres_rotations SET pending=0 WHERE next_id=?", r.Next.ID)
	must(e)
	must(s.RequestHATrustRevocation(ctx, j, trust.ID, r.Next.ID))
	must(s.Close())
	s, e = Open(file)
	must(e)
	check := func(kind, id string) {
		t.Helper()
		got, op, e := s.NextHAShutdown(ctx, j)
		must(e)
		if got != kind || op != id {
			t.Fatal(got, op)
		}
	}
	check("dcs", d.ID)
	stopping := dcsTransition(run, "stopping", "")
	must(s.UpdateHADCS(ctx, run, stopping))
	must(s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")))
	check("candidate", r.Next.ID)
	requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
	removing := pinned
	removing.Next = trustTransition(pinned.Next, "removing", "")
	must(s.UpdateHATrustRotation(ctx, pinned, removing))
	removed := removing
	removed.Next = trustTransition(removing.Next, "removed", "removed")
	must(s.UpdateHATrustRotation(ctx, removing, removed))
	check("trust", trust.ID)
	old := moveTrust(t, s, trust, "removing", "")
	moveTrust(t, s, old, "removed", "removed")
	check("done", d.ID)
	must(s.RequestHATrustRevocation(ctx, j, trust.ID, r.Next.ID))
	must(s.ReleaseHAHold(ctx, j.Server, j.Hold))
}

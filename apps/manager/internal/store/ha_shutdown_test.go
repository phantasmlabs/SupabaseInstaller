package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestHAShutdownSurvivesRestartAndRejectsStaleWorkers(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "ha-shutdown.db")
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	open := func() *Store { s, e := Open(file); must(e); return s }
	s := open()
	defer func() { s.Close() }()
	d, _, _ := readyDCS(t, s)
	_, running := readySeed(t, s, d)
	must(s.HoldHA(ctx, d.ServerID, d.ID))
	holds, e := s.HAMaintenance(ctx)
	must(e)
	j := HAShutdown{d.ServerID, holds[d.ServerID], d.ID}
	pending := func(want bool) {
		t.Helper()
		tokens, runs, err := s.HAMaintenanceInventory(ctx)
		must(err)
		if tokens[j.Server] != j.Hold || (want && runs[j.Server] != j.Run) || (!want && len(runs) != 0) {
			t.Fatal("inconsistent inventory", tokens, runs)
		}
		jobs, err := s.PendingHAShutdowns(ctx)
		must(err)
		if want && (len(jobs) != 1 || jobs[0] != j) || !want && len(jobs) != 0 {
			t.Fatal("pending", jobs)
		}
	}
	next := func(kind string) {
		t.Helper()
		k, id, e := s.NextHAShutdown(ctx, j)
		must(e)
		if k != kind || id != j.Run {
			t.Fatal(k, id)
		}
	}
	pending(false)
	_, _, e = s.NextHAShutdown(ctx, j)
	requireHAConflict(t, e)
	for _, bad := range []HAShutdown{{j.Run, j.Hold, j.Run}, {j.Server, j.Run, j.Run}, {j.Server, j.Hold, j.Hold}} {
		requireHAConflict(t, s.RequestHAShutdown(ctx, bad))
	}
	pending(false)
	must(s.RequestHAShutdown(ctx, j))
	must(s.RequestHAShutdown(ctx, j))
	pending(true)
	next("dcs")
	requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
	stopping := dcsTransition(running, "stopping", "")
	must(s.UpdateHADCS(ctx, running, stopping))
	partial := stopping
	partial.Members[0].State = "stopped"
	partial.UpdatedAt = time.Now().UTC()
	must(s.UpdateHADCS(ctx, stopping, partial))
	must(s.Close())
	s = open()
	pending(true)
	next("dcs")
	requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
	must(s.UpdateHADCS(ctx, partial, dcsTransition(partial, "stopped", "stopped")))
	pending(false)
	next("done")
	must(s.RequestHAShutdown(ctx, j))
	must(s.ReleaseHAHold(ctx, j.Server, j.Hold))
	_, _, e = s.NextHAShutdown(ctx, j)
	requireHAConflict(t, e)
	requireHAConflict(t, s.RequestHAShutdown(ctx, j))
}

func TestHAShutdownDependencyOrder(t *testing.T) {
	t.Run("private", func(t *testing.T) { checkShutdownOrder(t, false) })
	t.Run("social", func(t *testing.T) { checkShutdownOrder(t, true) })
}

func checkShutdownOrder(t *testing.T, social bool) {
	ctx := t.Context()
	s, p, b, c := startingStandbys(t)
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	move := func(b *contracts.HAStandby, state string) {
		t.Helper()
		after := *b
		after.State, after.UpdatedAt = state, time.Now().UTC()
		must(s.UpdateHAStandby(ctx, *b, after))
		*b = after
	}
	requireHAConflict(t, s.HoldHA(ctx, p.ServerID, p.DCSID))
	move(&b, "running")
	move(&c, "running")
	replicas := [2]string{b.ID, c.ID}
	var writers []contracts.HAWriter
	var writerIDs []string
	for i := range 3 {
		now := time.Now().UTC()
		w := contracts.HAWriter{ID: fmt.Sprintf("%032x", 22100+i), PrimaryID: p.ID, ServerID: p.ServerID, SeedID: p.SeedID, DCSID: p.DCSID, WorkspaceID: p.WorkspaceID, ManifestSHA256: p.ManifestSHA256, SystemID: p.SystemID, Seat: string(rune('A' + i)), NodeID: fmt.Sprintf("node-%c", 'a'+i), Port: 5432, State: "starting", CreatedAt: now, UpdatedAt: now}
		must(s.BeginHAWriter(ctx, w, replicas))
		running := w
		running.State, running.UpdatedAt = "running", time.Now().UTC()
		must(s.UpdateHAWriter(ctx, w, running))
		writers = append(writers, running)
		writerIDs = append(writerIDs, w.ID)
	}
	now := time.Now().UTC()
	a := contracts.HAApp{ID: fmt.Sprintf("%032x", 22400), PrimaryID: p.ID, ServerID: p.ServerID, SeedID: p.SeedID, DCSID: p.DCSID, WorkspaceID: p.WorkspaceID, ManifestSHA256: p.ManifestSHA256, SystemID: p.SystemID, Seat: "C", NodeID: c.NodeID, Rest: 1, Functions: 1, Auth: 1, Storage: 1, Supavisor: 1, StorageBackendSHA256: fmt.Sprintf("%064x", 112), State: "starting", CreatedAt: now, UpdatedAt: now}
	if social {
		a.AuthManualLinking = true
		a.AuthEgress = "login.example.com:192.0.2.10"
		a.AuthAPI, a.AuthSite = "https://api.example.com", "https://app.example.com"
	}
	must(s.BeginHAApp(ctx, a, replicas, writerIDs))
	appState := func(state string) {
		next := a
		next.State, next.UpdatedAt = state, time.Now().UTC()
		must(s.UpdateHAApp(ctx, a, next))
		a = next
	}
	appState("running")
	now = time.Now().UTC()
	g := contracts.HAGateway{PerSeat: true, ID: fmt.Sprintf("%032x", 22500), PrimaryID: p.ID, ServerID: p.ServerID, Seat: a.Seat, NodeID: a.NodeID, Apps: []contracts.HAApp{a}, State: "starting", CreatedAt: now, UpdatedAt: now}
	must(s.BeginHAGateway(ctx, g))
	gatewayState := func(state string) {
		next := g
		next.State, next.UpdatedAt = state, time.Now().UTC()
		must(s.UpdateHAGateway(ctx, g, next))
		g = next
	}
	gatewayState("running")
	if s.HASocialReady(ctx, p.ServerID, a.AuthAPI, a.AuthSite, a.AuthEgress) != social || s.HASocialReady(ctx, p.ServerID, a.AuthAPI, "https://other.example.com", a.AuthEgress) {
		t.Fatal("unexpected HA social binding")
	}
	must(s.HoldHA(ctx, p.ServerID, p.DCSID))
	if s.HASocialReady(ctx, p.ServerID, a.AuthAPI, a.AuthSite, a.AuthEgress) {
		t.Fatal("social login still enabled in maintenance")
	}
	holds, e := s.HAMaintenance(ctx)
	must(e)
	j := HAShutdown{p.ServerID, holds[p.ServerID], p.DCSID}
	must(s.RequestHAShutdown(ctx, j))
	expect := func(want, expectedID string) {
		t.Helper()
		kind, id, err := s.NextHAShutdown(ctx, j)
		must(err)
		if kind != want || id != expectedID {
			t.Fatal(kind, id)
		}
	}
	expect("gateway", g.ID)
	gatewayState("stopping")
	expect("gateway", g.ID)
	gatewayState("stopped")
	expect("app", a.ID)
	appState("stopping")
	appState("stopped")
	for _, w := range writers {
		expect("writer", w.ID)
		for _, state := range []string{"stopping", "stopped"} {
			next := w
			next.State, next.UpdatedAt = state, time.Now().UTC()
			must(s.UpdateHAWriter(ctx, w, next))
			w = next
		}
	}
	for _, seat := range []*contracts.HAStandby{&b, &c} {
		expect("standby", seat.ID)
		move(seat, "stopping")
		expect("standby", seat.ID)
		move(seat, "stopped")
	}
	expect("primary", p.ID)
	for _, state := range []string{"stopping", "stopped"} {
		after := p
		after.State, after.UpdatedAt = state, time.Now().UTC()
		must(s.UpdateHAPrimary(ctx, p, after))
		p = after
	}
	expect("dcs", p.DCSID)
}

func TestHAShutdownAndCertificateRecoveryInterlock(t *testing.T) {
	ctx := t.Context()
	s, e := Open(filepath.Join(t.TempDir(), "interlock.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	d, cur, _ := readyDCS(t, s)
	_, _ = readySeed(t, s, d)
	a := contracts.HATrustRotation{CurrentID: cur.ID, Next: cur}
	a.Next.ID = strings.Repeat("a", 32)
	a.Next.CreatedAt = time.Now().UTC()
	a.Next = trustTransition(a.Next, "installing", "pending")
	a.Next.ExpiresAt = cur.ExpiresAt.Add(time.Hour)
	must(s.BeginHATrustRotation(ctx, a))
	b := a
	b.Next = trustTransition(a.Next, "installed", "verified")
	must(s.UpdateHATrustRotation(ctx, a, b))
	pair := b
	pair.Digests = [3]string{strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)}
	must(s.UpdateHATrustRotation(ctx, b, pair))
	must(s.HoldHA(ctx, d.ServerID, d.ID))
	holds, e := s.HAMaintenance(ctx)
	must(e)
	job := HAShutdown{d.ServerID, holds[d.ServerID], d.ID}
	claim := func(direction int) (PostgresCheckpoint, error) {
		p, e := s.PostgresCheckpoint(ctx, pair.Next.ID)
		must(e)
		return s.ClaimPostgresReload(ctx, pair, p, direction)
	}
	step, e := claim(1)
	must(e)
	requireHAConflict(t, s.RequestHAShutdown(ctx, job))
	must(s.FinishPostgresReload(ctx, pair.Next.ID, step, true))
	requireHAConflict(t, s.RequestHAShutdown(ctx, job))
	back, e := claim(-1)
	must(e)
	must(s.FinishPostgresReload(ctx, pair.Next.ID, back, true))
	must(s.RequestHAShutdown(ctx, job))
	_, e = claim(1)
	requireHAConflict(t, e)
}

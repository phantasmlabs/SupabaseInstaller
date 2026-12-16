package store

import (
	"fmt"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func TestWriterRunOwnershipAndInterlock(t *testing.T) {
	ctx := t.Context()
	s, p, b, c := startingStandbys(t)
	ids := [2]string{b.ID, c.ID}
	newProxy := func(index int) contracts.HAWriter {
		now := time.Now().UTC()
		return contracts.HAWriter{ID: fmt.Sprintf("%032x", 22100+index), PrimaryID: p.ID, ServerID: p.ServerID, SeedID: p.SeedID, DCSID: p.DCSID, WorkspaceID: p.WorkspaceID, ManifestSHA256: p.ManifestSHA256, SystemID: p.SystemID, Seat: string(rune('A' + index)), NodeID: fmt.Sprintf("node-%c", 'a'+index), Port: 5432, State: "starting", CreatedAt: now, UpdatedAt: now}
	}
	requireHAConflict(t, s.BeginHAWriter(ctx, newProxy(0), ids))
	for _, v := range []*contracts.HAStandby{&b, &c} {
		next := *v
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if err := s.UpdateHAStandby(ctx, *v, next); err != nil {
			t.Fatal(err)
		}
		*v = next
	}
	a, second := newProxy(0), newProxy(1)
	for _, edit := range []func(*contracts.HAWriter){
		func(w *contracts.HAWriter) { w.Seat = "D" },
		func(w *contracts.HAWriter) { w.ID = c.ID },
		func(w *contracts.HAWriter) { w.NodeID = b.NodeID },
		func(w *contracts.HAWriter) { w.Port = 6543 },
		func(w *contracts.HAWriter) { w.SystemID = "1" },
		func(w *contracts.HAWriter) { w.State = "running" },
	} {
		bad := a
		edit(&bad)
		requireHAConflict(t, s.BeginHAWriter(ctx, bad, ids))
	}
	requireHAConflict(t, s.BeginHAWriter(ctx, a, [2]string{c.ID, b.ID}))
	stop := b
	stop.State = "stopping"
	pinned := func() {
		t.Helper()
		stop.UpdatedAt = time.Now().UTC()
		requireHAConflict(t, s.UpdateHAStandby(ctx, b, stop))
	}
	transition := func(w *contracts.HAWriter, state string) {
		t.Helper()
		next := *w
		next.State, next.UpdatedAt = state, time.Now().UTC()
		if err := s.UpdateHAWriter(ctx, *w, next); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.UpdateHAWriter(ctx, *w, next))
		*w = next
	}
	for _, w := range []*contracts.HAWriter{&a, &second} {
		if err := s.BeginHAWriter(ctx, *w, ids); err != nil {
			t.Fatal(err)
		}
		pinned()
		dup := *w
		dup.ID = fmt.Sprintf("%032x", 22200)
		requireHAConflict(t, s.BeginHAWriter(ctx, dup, ids))
		transition(w, "running")
		pinned()
	}
	if got, err := s.HAWriters(ctx); err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
	third := newProxy(2)
	newApp := func() contracts.HAApp {
		now := time.Now().UTC()
		return contracts.HAApp{ID: fmt.Sprintf("%032x", 22400), PrimaryID: p.ID, ServerID: p.ServerID, SeedID: p.SeedID, DCSID: p.DCSID, WorkspaceID: p.WorkspaceID, ManifestSHA256: p.ManifestSHA256, SystemID: p.SystemID, Seat: "C", NodeID: third.NodeID, Rest: 1, Functions: 1, State: "starting", CreatedAt: now, UpdatedAt: now}
	}
	requireHAConflict(t, s.BeginHAApp(ctx, newApp(), ids, []string{a.ID, second.ID}))
	partial := newApp()
	result, err := s.db.ExecContext(ctx, `INSERT INTO ha_apps(id,primary_id,seat,state,created_at_ns,updated_at_ns,rest_count,functions_count) VALUES(?,?,?,'starting',?,?,1,1)`, partial.ID, p.ID, partial.Seat, partial.CreatedAt.UnixNano(), partial.UpdatedAt.UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 0 {
		t.Fatal("missing planned writer", affected, err)
	}
	if err := s.BeginHAWriter(ctx, third, ids); err != nil {
		t.Fatal(err)
	}
	transition(&third, "running")
	routes := []string{a.ID, second.ID, third.ID}
	app := newApp()
	app.Functions = 2
	app.Auth, app.Storage, app.Supavisor, app.StorageBackendSHA256 = 1, 1, 1, fmt.Sprintf("%064x", 112)

	bad := app
	bad.Rest = 3
	requireHAConflict(t, s.BeginHAApp(ctx, bad, ids, routes))
	bad.Rest, bad.Functions = 1, 3
	requireHAConflict(t, s.BeginHAApp(ctx, bad, ids, routes))
	requireHAConflict(t, s.BeginHAApp(ctx, app, ids, []string{second.ID, a.ID, third.ID}))
	if err := s.BeginHAApp(ctx, app, ids, routes); err != nil {
		t.Fatal(err)
	}
	if stored, err := s.HAApp(ctx, app.ID); err != nil || stored != app {
		t.Fatal("lost service identity", err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE ha_apps SET rest_count=2 WHERE id=?", app.ID); err == nil {
		t.Fatal("changed replica count on active application")
	}
	requireHAConflict(t, s.BeginHAApp(ctx, app, ids, routes))
	advanceApp := func(state string) {
		t.Helper()
		for _, w := range []contracts.HAWriter{a, second, third} {
			stop := w
			stop.State, stop.UpdatedAt = "stopping", time.Now().UTC()
			requireHAConflict(t, s.UpdateHAWriter(ctx, w, stop))
		}
		next := app
		next.State, next.UpdatedAt = state, time.Now().UTC()
		if err := s.UpdateHAApp(ctx, app, next); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.UpdateHAApp(ctx, app, next))
		app = next
	}
	advanceApp("running")
	checkGatewayOwnership(t, s, app, ids, routes)
	// Both proxy and application identities survive a planned leadership change.
	now := time.Now().UTC()
	h := contracts.HASwitch{ID: fmt.Sprintf("%032x", 22300), PrimaryID: p.ID, ServerID: p.ServerID, SystemID: p.SystemID, Leader: "A", Target: "B", State: "switching", CreatedAt: now, UpdatedAt: now}
	if err := s.ClaimHASwitch(ctx, contracts.HASwitch{}, h, ids); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.BeginHAWriter(ctx, newProxy(2), ids))
	closed := h
	closed.State, closed.Target, closed.UpdatedAt = "closed", "A", time.Now().UTC()
	if err := s.FinishHASwitch(ctx, h, closed); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.HAApps(ctx); err != nil || len(rows) != 1 || rows[0] != app {
		t.Fatal(rows, err)
	}
	advanceApp("stopping")
	advanceApp("stopped")
	functionApp := newApp()
	functionApp.ID = fmt.Sprintf("%032x", 22401)
	checkFunctionSnapshot(t, s, functionApp, ids, routes)
	if rows, err := s.HAApps(ctx); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	requireHAConflict(t, s.BeginHAApp(ctx, app, ids, routes))
	for _, w := range []*contracts.HAWriter{&a, &second, &third} {
		if got, err := s.HAWriter(ctx, w.ID); err != nil || got != *w {
			t.Fatal(got, err)
		}
		pinned()
		transition(w, "stopping")
		pinned()
		transition(w, "stopped")
	}
	if got, err := s.HAWriters(ctx); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	requireHAConflict(t, s.BeginHAWriter(ctx, newProxy(0), ids))
	stop.UpdatedAt = time.Now().UTC()
	if err := s.UpdateHAStandby(ctx, b, stop); err != nil {
		t.Fatal(err)
	}

	// Recreate a pre-053 database and verify old runs inherit both reserved counts.
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER ha_app_replicas_reserved;
 DROP TRIGGER ha_app_replicas_immutable;
 ALTER TABLE ha_apps DROP COLUMN rest_count;
 ALTER TABLE ha_apps DROP COLUMN functions_count;
 DELETE FROM schema_migrations WHERE version=53;`); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrations(s.db); err != nil {
		t.Fatal(err)
	}
	app.Rest, app.Functions = 2, 2
	if got, err := s.HAApp(ctx, app.ID); err != nil || got != app {
		t.Fatal("legacy counts", got, err)
	}
}

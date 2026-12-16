package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

// Exercise the gateway on the same real HA allocation as the app and writers.
func checkGatewayOwnership(t *testing.T, s *Store, app contracts.HAApp, replicas [2]string, writers []string) {
	ctx := t.Context()
	now := time.Now().UTC()
	g := contracts.HAGateway{PerSeat: true, ID: fmt.Sprintf("%032x", 22500), PrimaryID: app.PrimaryID, ServerID: app.ServerID, Seat: app.Seat, NodeID: app.NodeID, Apps: []contracts.HAApp{app}, State: "starting", CreatedAt: now, UpdatedAt: now}
	for _, edit := range []func(*contracts.HAGateway){
		func(x *contracts.HAGateway) { x.Seat = "A" },
		func(x *contracts.HAGateway) { x.NodeID = "wrong" },
		func(x *contracts.HAGateway) { x.Apps = nil },
		func(x *contracts.HAGateway) { x.Apps[0].Functions++ },
		func(x *contracts.HAGateway) { x.Apps[0].ID = fmt.Sprintf("%032x", 22600) },
	} {
		bad := g
		bad.Apps = []contracts.HAApp{app}
		edit(&bad)
		requireHAConflict(t, s.BeginHAGateway(ctx, bad))
	}
	if err := s.BeginHAGateway(ctx, g); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"running", "stopping", "stopped"} {
		rows, err := s.HAGateways(ctx)
		if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], g) {
			t.Fatal("gateway snapshot", rows, err)
		}
		other := g
		other.ID, other.State = fmt.Sprintf("%032x", 22501), "starting"
		other.UpdatedAt = other.CreatedAt
		requireHAConflict(t, s.BeginHAGateway(ctx, other))
		stop := app
		stop.State, stop.UpdatedAt = "stopping", time.Now().UTC()
		requireHAConflict(t, s.UpdateHAApp(ctx, app, stop))
		extra := app
		extra.ID, extra.State, extra.Seat, extra.NodeID = fmt.Sprintf("%032x", 22502), "starting", "A", "node-a"
		extra.CreatedAt = time.Now().UTC()
		extra.UpdatedAt = extra.CreatedAt
		requireHAConflict(t, s.BeginHAApp(ctx, extra, replicas, writers))
		next := g
		next.State, next.UpdatedAt = state, time.Now().UTC()
		if err := s.UpdateHAGateway(ctx, g, next); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.UpdateHAGateway(ctx, g, next))
		g = next
	}
	if rows, err := s.HAGateways(ctx); err != nil || len(rows) != 0 {
		t.Fatal("stopped gateway remained active", err)
	}
	if got, err := s.HAGateway(ctx, g.ID); err != nil || !reflect.DeepEqual(got, g) {
		t.Fatal("lost stopped gateway", err)
	}
	g.State, g.UpdatedAt = "starting", g.CreatedAt
	requireHAConflict(t, s.BeginHAGateway(ctx, g))
	checkGatewayMigrationAndSeats(t, s, app, replicas, writers)
}

// Simulate a Manager upgrade while a legacy singleton is still serving.
func checkGatewayMigrationAndSeats(t *testing.T, s *Store, c contracts.HAApp, replicas [2]string, writers []string) {
	t.Helper()
	ctx := t.Context()
	a := c
	a.Functions = 1
	a.ID, a.Seat, a.NodeID, a.State = fmt.Sprintf("%032x", 23000), "A", "node-a", "starting"
	a.CreatedAt = time.Now().UTC()
	a.UpdatedAt = a.CreatedAt
	if err := s.BeginHAApp(ctx, a, replicas, writers); err != nil {
		t.Fatal(err)
	}
	updateApp := func(app *contracts.HAApp, state string) {
		t.Helper()
		next := *app
		next.State, next.UpdatedAt = state, time.Now().UTC()
		if err := s.UpdateHAApp(ctx, *app, next); err != nil {
			t.Fatal(err)
		}
		*app = next
	}
	updateApp(&a, "running")
	apps := []contracts.HAApp{a, c}
	legacySQL, err := migrationFiles.ReadFile("migrations/037_ha_gateways.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, dropGatewayMode+dropReleasePins+`DROP TRIGGER ha_gateway_pin_apps;
 DROP TRIGGER ha_gateway_freeze_apps;
 DROP TABLE ha_gateways;
 DELETE FROM schema_migrations WHERE version=39;`+string(legacySQL)); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(apps)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	legacyID := fmt.Sprintf("%032x", 23100)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO ha_gateways(id,primary_id,seat,apps_json,state,created_at_ns,updated_at_ns)
 VALUES(?,?,?,?,'starting',?,?)`, legacyID, c.PrimaryID, c.Seat, string(raw), now.UnixNano(), now.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE ha_gateways SET state='running' WHERE id=?`, legacyID); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrations(s.db); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.HAGateway(ctx, legacyID)
	if err != nil || legacy.PerSeat || legacy.State != "running" || !reflect.DeepEqual(legacy.Apps, apps) {
		t.Fatal("lost legacy identity", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE ha_gateways SET per_seat=1 WHERE id=?`, legacyID); err == nil {
		t.Fatal("legacy gateway changed identity")
	}
	makeGateway := func(app contracts.HAApp, n int) contracts.HAGateway {
		now := time.Now().UTC()
		return contracts.HAGateway{PerSeat: true, ID: fmt.Sprintf("%032x", n), PrimaryID: app.PrimaryID, ServerID: app.ServerID, Seat: app.Seat, NodeID: app.NodeID, State: "starting", Apps: apps, CreatedAt: now, UpdatedAt: now}
	}
	advance := func(g *contracts.HAGateway, state string) {
		t.Helper()
		next := *g
		next.State, next.UpdatedAt = state, time.Now().UTC()
		if err := s.UpdateHAGateway(ctx, *g, next); err != nil {
			t.Fatal(err)
		}
		*g = next
	}
	requireHAConflict(t, s.BeginHAGateway(ctx, makeGateway(a, 23200)))
	advance(&legacy, "stopping")
	requireHAConflict(t, s.BeginHAGateway(ctx, makeGateway(a, 23200)))
	advance(&legacy, "stopped")
	first, second := makeGateway(a, 23200), makeGateway(c, 23201)
	for _, g := range []*contracts.HAGateway{&first, &second} {
		if err := s.BeginHAGateway(ctx, *g); err != nil {
			t.Fatal(err)
		}
		advance(g, "running")
	}
	if rows, err := s.HAGateways(ctx); err != nil || len(rows) != 2 || !rows[0].PerSeat || !rows[1].PerSeat {
		t.Fatal("missing gateway", err)
	}
	requireHAConflict(t, s.BeginHAGateway(ctx, makeGateway(a, 23202)))
	advance(&first, "stopping")
	advance(&first, "stopped")
	if got, err := s.HAGateway(ctx, second.ID); err != nil || !reflect.DeepEqual(got, second) {
		t.Fatal("changed sibling", err)
	}
	pending := a
	pending.State, pending.UpdatedAt = "stopping", time.Now().UTC()
	requireHAConflict(t, s.UpdateHAApp(ctx, a, pending))
	advance(&second, "stopping")
	requireHAConflict(t, s.UpdateHAApp(ctx, a, pending))
	advance(&second, "stopped")
	local := makeGateway(c, 23300)
	local.LocalOnly = true
	requireHAConflict(t, s.BeginHAGateway(ctx, local))
	local.Apps = []contracts.HAApp{c}
	if err := s.BeginHAGateway(ctx, local); err != nil {
		t.Fatal(err)
	}
	advance(&local, "running")
	requireHAConflict(t, s.BeginHAGateway(ctx, makeGateway(a, 23301)))
	peer := makeGateway(a, 23302)
	peer.LocalOnly = true
	peer.Apps = []contracts.HAApp{a}
	if err := s.BeginHAGateway(ctx, peer); err != nil {
		t.Fatal(err)
	}
	advance(&peer, "running")
	checkScaleReservations(t, s, peer, local)
	a, err = s.HAApp(ctx, a.ID)
	if err != nil || a.State != "stopping" {
		t.Fatal("app stop reservation", err)
	}
	updateApp(&a, "stopped")
	if got, err := s.HAGateway(ctx, local.ID); err != nil || !reflect.DeepEqual(got, local) {
		t.Fatal("lost isolated route", err)
	}
	advance(&local, "stopping")
	advance(&local, "stopped")
}

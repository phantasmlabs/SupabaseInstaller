package store

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestHAFunctionVersionsAndRetirement(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "functions.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	enrollHASeats(t, s)
	r := allocationLease(0)
	server := readyServer(t, s, r, "functions", 1)
	id := server.ID
	source := []byte("encrypted-source-envelope")
	sha := strings.Repeat("a", 64)
	if err := s.PutHAFunction(ctx, id, "echo", sha, source); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"main", "health", "../name", "A", ""} {
		requireHAConflict(t, s.PutHAFunction(ctx, id, name, sha, source))
	}
	requireHAConflict(t, s.PutHAFunction(ctx, id, "echo", sha, nil))
	requireHAConflict(t, s.PutHAFunction(ctx, id, "echo", sha, make([]byte, (24<<10)+1)))
	requireHAConflict(t, s.PutHAFunction(ctx, id, "echo", strings.ToUpper(sha), source))
	receipt, err := s.StageHAFunction(ctx, id, "echo", sha, source)
	if err != nil || len(receipt.OperationID) != 32 || receipt.SHA256 != sha || receipt.Active {
		t.Fatal(receipt, err)
	}
	for _, data := range [][]byte{source, []byte("replacement")} {
		if err := s.PutHAFunction(ctx, id, "echo", sha, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SelectHAFunction(ctx, id, "echo", sha, ""); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.SelectHAFunction(ctx, id, "echo", sha, ""))
	if err := s.SelectHAFunction(ctx, id, "echo", strings.Repeat("b", 64), sha); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := s.HAFunctionVersions(ctx, id)
	if err != nil || len(versions) != 1 || versions[0].OperationID != receipt.OperationID || !versions[0].Active || versions[0].SHA256 != sha || versions[0].CreatedAt.IsZero() {
		t.Fatal(versions, err)
	}
	if got, err := s.HAFunctionCiphertext(ctx, id, "echo", sha); err != nil || !bytes.Equal(got, source) {
		t.Fatal("changed ciphertext", err)
	}
	for i := 1; i < 64; i++ {
		name := fmt.Sprintf("fn-%02d", i)
		if err := s.PutHAFunction(ctx, id, name, sha, source); err != nil {
			t.Fatal(err)
		}
		if i < 8 {
			if err := s.SelectHAFunction(ctx, id, name, sha, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	requireHAConflict(t, s.SelectHAFunction(ctx, id, "fn-08", sha, ""))
	requireHAConflict(t, s.PutHAFunction(ctx, id, "too-many", sha, source))
	if err := s.PutHAFunction(ctx, id, "echo", sha, source); err != nil {
		t.Fatal("retry at quota", err)
	}
	requireHAConflict(t, s.DeleteHAFunction(ctx, id, "echo", sha))
	requireHAConflict(t, s.DeleteHAFunction(ctx, id, "health", sha))
	requireHAConflict(t, s.DeleteHAFunction(ctx, id, "fn-08", strings.ToUpper(sha)))
	if _, err := s.db.ExecContext(ctx, "DELETE FROM ha_function_versions WHERE server_id=? AND name='echo'", id); err == nil {
		t.Fatal("trigger allowed selected version removal")
	}
	for range 2 {
		if err := s.DeleteHAFunction(ctx, id, "fn-08", sha); err != nil {
			t.Fatal("delete or retry failed", err)
		}
	}
	if _, err := s.HAFunctionCiphertext(ctx, id, "fn-08", sha); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted ciphertext still accessible", err)
	}
	if err := s.PutHAFunction(ctx, id, "replacement", sha, source); err != nil {
		t.Fatal("quota not reclaimed", err)
	}
	if got, err := s.HAFunctionCiphertext(ctx, id, "echo", sha); err != nil || !bytes.Equal(got, source) {
		t.Fatal("deleted another name with same digest", err)
	}
	if err := s.RetireHAServer(ctx, id); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.PutHAFunction(ctx, id, "echo", sha, source))
	requireHAConflict(t, s.DeleteHAFunction(ctx, id, "echo", sha))
	if _, err := s.HAFunctionCiphertext(ctx, id, "echo", sha); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM ha_function_versions WHERE server_id=?", id).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func checkFunctionSnapshot(t *testing.T, s *Store, app contracts.HAApp, ids [2]string, writers []string) {
	t.Helper()
	ctx := t.Context()
	id := app.ServerID
	v1, v2 := strings.Repeat("1", 64), strings.Repeat("2", 64)
	for _, sha := range []string{v1, v2} {
		if err := s.PutHAFunction(ctx, id, "echo", sha, []byte("encrypted")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SelectHAFunction(ctx, id, "echo", v1, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SelectHAFunction(ctx, id, "echo", v2, v1); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.BeginHAApp(ctx, app, ids, writers))
	snapshot := []contracts.HAFunctionVersion{{Name: "echo", SHA256: v1, ServerID: id, Active: true}}
	requireHAConflict(t, s.BeginHAAppWithFunctions(ctx, app, ids, writers, snapshot))
	snapshot[0].SHA256 = v2
	requireHAConflict(t, s.BeginHAAppWithFunctions(ctx, app, ids, writers, snapshot))
	app.RequireJWT = true
	checkGuardedDrain(t, s, app, ids, writers, snapshot, v1, v2)
	app.CreatedAt = time.Now().UTC()
	app.UpdatedAt = app.CreatedAt
	if err := s.BeginHAAppWithFunctions(ctx, app, ids, writers, snapshot); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"running", "stopping", "stopped"} {
		if app.State == "running" {
			// Reconstruct the upgrade boundary while the old selection is still frozen.
			if _, err := s.db.ExecContext(ctx, dropGatewayMode+`
 DROP TRIGGER ha_gateway_no_replacement;
 DROP TRIGGER ha_gateway_identity_immutable;
 DROP TRIGGER ha_gateway_pin_apps;
 DROP TRIGGER ha_gateway_freeze_apps;
 DROP TRIGGER ha_gateway_release_match;
 ALTER TABLE ha_gateways DROP COLUMN local_only;`+strings.Replace(dropReleasePins, "DROP TRIGGER ha_gateway_release_match;", "", 1)); err != nil {
				t.Fatal(err)
			}
			if err := applyMigrations(s.db); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			gateway := contracts.HAGateway{PerSeat: true, ID: fmt.Sprintf("%032x", 24100), PrimaryID: app.PrimaryID, ServerID: id, Seat: app.Seat, NodeID: app.NodeID, State: "starting", Apps: []contracts.HAApp{app}, CreatedAt: now, UpdatedAt: now}
			if err := s.RollHAFunction(ctx, id, "echo", v1, v2); err != nil {
				t.Fatal(err)
			}
			progress, err := s.HARolloutSeats(ctx, id)
			if err != nil || len(progress) != 1 || progress[0] != (RolloutSeat{"", app.Seat, "echo", v1, v2, "restart-app"}) {
				t.Fatalf("rollout %v %v", progress, err)
			}
			requireHAConflict(t, s.BeginHAGateway(ctx, gateway))
			releases, err := s.HAAppReleases(ctx, app.ID)
			if err != nil || len(releases) != 1 || releases[0].SHA256 != v2 {
				t.Fatal("lost running pin", err)
			}
			requireHAConflict(t, s.DeleteHAFunction(ctx, id, "echo", v2))
			requireHAConflict(t, s.RollHAFunction(ctx, id, "echo", v1, v2))
			if err := s.RollHAFunction(ctx, id, "echo", v2, v1); err != nil {
				t.Fatal("rollback", err)
			}
			if err := s.BeginHAGateway(ctx, gateway); err != nil {
				t.Fatal("gateway after rollback", err)
			}
			requireHAConflict(t, s.RollHAFunction(ctx, id, "echo", v1, v2))
			for _, status := range []string{"stopping", "stopped"} {
				next := gateway
				next.State, next.UpdatedAt = status, time.Now().UTC()
				if err := s.UpdateHAGateway(ctx, gateway, next); err != nil {
					t.Fatal(err)
				}
				gateway = next
			}
			gateway.ID, gateway.LocalOnly, gateway.State = fmt.Sprintf("%032x", 24101), true, "starting"
			gateway.CreatedAt = time.Now().UTC()
			gateway.UpdatedAt = gateway.CreatedAt
			if err := s.BeginHAGateway(ctx, gateway); err != nil {
				t.Fatal(err)
			}
			for _, status := range []string{"running", "stopping", "stopped"} {
				next := gateway
				next.State, next.UpdatedAt = status, time.Now().UTC()
				if err := s.UpdateHAGateway(ctx, gateway, next); err != nil {
					t.Fatal(err)
				}
				gateway = next
				if status == "running" {
					if err := s.RollHAFunction(ctx, id, "echo", v1, v2); err != nil {
						t.Fatal(err)
					}
				}
				checkStep := func(want string) {
					t.Helper()
					got, err := s.HARolloutSeats(ctx, id)
					if err != nil || len(got) != 1 || got[0].Step != want {
						t.Fatalf("expected %s, got %v %v", want, got, err)
					}
				}
				checkStep(map[string]string{"running": "drain", "stopping": "check-gateway", "stopped": "restart-app"}[status])
				if status == "stopped" {
					if err := s.RollHAFunction(ctx, id, "echo", v2, v1); err != nil {
						t.Fatal(err)
					}
					checkStep("restore-gateway")
				}
			}
		} else {
			requireHAConflict(t, s.RollHAFunction(ctx, id, "echo", v1, v2))
		}
		requireHAConflict(t, s.SelectHAFunction(ctx, id, "echo", v1, v2))
		requireHAConflict(t, s.SelectHAFunction(ctx, id, "echo", "", v2))
		if err := s.PutHAFunction(ctx, id, "next", v1, []byte("queued")); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.SelectHAFunction(ctx, id, "next", v1, ""))
		requireHAConflict(t, s.DeleteHAFunction(ctx, id, "echo", v2))
		if err := s.DeleteHAFunction(ctx, id, "next", v1); err != nil {
			t.Fatal("inactive version locked during run", err)
		}
		next := app
		next.State, next.UpdatedAt = state, time.Now().UTC()
		if err := s.UpdateHAApp(ctx, app, next); err != nil {
			t.Fatal(err)
		}
		app = next
	}
	progress, err := s.HARolloutSeats(ctx, id)
	if err != nil || len(progress) != 1 || progress[0] != (RolloutSeat{"", app.Seat, "echo", v2, v1, "start-app"}) {
		t.Fatalf("lost offline seat after rollback: %v %v", progress, err)
	}
	if err := s.SelectHAFunction(ctx, id, "echo", v1, v2); err != nil {
		t.Fatal(err)
	}
	if err := s.SelectHAFunction(ctx, id, "echo", "", v1); err != nil {
		t.Fatal(err)
	}
}

func checkGuardedDrain(t *testing.T, s *Store, base contracts.HAApp, ids [2]string, writers []string, snapshot []contracts.HAFunctionVersion, target, previous string) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	apps := []contracts.HAApp{base, base}
	apps[0].Seat, apps[0].NodeID = "A", "node-a"
	gates := make([]contracts.HAGateway, 2)
	for i, a := range apps {
		a.ID = fmt.Sprintf("%032x", 25200+i)
		a.CreatedAt = time.Now().UTC()
		a.UpdatedAt = a.CreatedAt
		must(s.BeginHAAppWithFunctions(ctx, a, ids, writers, snapshot))
		next := a
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		must(s.UpdateHAApp(ctx, a, next))
		apps[i] = next
	}
	for i, a := range apps {
		now := time.Now().UTC()
		g := contracts.HAGateway{ID: fmt.Sprintf("%032x", 25300+i), LocalOnly: true, PerSeat: true, PrimaryID: a.PrimaryID, ServerID: a.ServerID, NodeID: a.NodeID, Seat: a.Seat, Apps: []contracts.HAApp{a}, State: "starting", CreatedAt: now, UpdatedAt: now}
		must(s.BeginHAGateway(ctx, g))
		next := g
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		must(s.UpdateHAGateway(ctx, g, next))
		gates[i] = next
	}
	must(s.RollHAFunction(ctx, base.ServerID, "echo", target, previous))
	_, err := s.ReserveRolloutDrain(ctx, gates[0], gates[1], "echo", previous)
	requireHAConflict(t, err)
	_, err = s.ReserveRolloutDrain(ctx, gates[0], gates[0], "echo", target)
	requireHAConflict(t, err)
	stopping, err := s.ReserveRolloutDrain(ctx, gates[0], gates[1], "echo", target)
	must(err)
	_, err = s.ReserveRolloutDrain(ctx, gates[1], gates[0], "echo", target)
	requireHAConflict(t, err)
	gates[0] = stopping
	_, err = s.ReserveRolloutRestart(ctx, stopping, gates[1], "echo", target)
	requireHAConflict(t, err)
	drained := stopping
	drained.State, drained.UpdatedAt = "stopped", time.Now().UTC()
	must(s.UpdateHAGateway(ctx, stopping, drained))
	progress, err := s.HARolloutSeats(ctx, base.ServerID)
	must(err)
	if len(progress) != 2 || progress[0].DrainedID != drained.ID || progress[0].Step != "restart-app" {
		t.Fatalf("missing resume intent %v", progress)
	}
	_, err = s.ReserveRolloutRestart(ctx, drained, gates[1], "echo", previous)
	requireHAConflict(t, err)
	pins := map[string]string{drained.Seat: drained.ID, gates[1].Seat: gates[1].ID}
	requireHAConflict(t, s.RollbackHAFunction(ctx, base.ServerID, "echo", previous, target, map[string]string{drained.Seat: gates[1].ID, gates[1].Seat: drained.ID}))
	must(s.RollbackHAFunction(ctx, base.ServerID, "echo", previous, target, pins))
	requireHAConflict(t, s.RollbackHAFunction(ctx, base.ServerID, "echo", previous, target, pins))
	progress, err = s.HARolloutSeats(ctx, base.ServerID)
	must(err)
	if progress[0].DrainedID != drained.ID || progress[0].Step != "restore-gateway" {
		t.Fatal("rollback lost drain", progress)
	}
	same, err := s.ReserveRolloutRestart(ctx, drained, gates[1], "echo", previous)
	must(err)
	if same.ID != "" {
		t.Fatal("rollback would restart a matching app")
	}
	requireHAConflict(t, s.DeleteHAFunction(ctx, base.ServerID, "echo", target))
	must(s.RollHAFunction(ctx, base.ServerID, "echo", target, previous))
	old, err := s.ReserveRolloutRestart(ctx, drained, gates[1], "echo", target)
	must(err)
	if old.ID != apps[0].ID || old.State != "stopping" {
		t.Fatal("wrong app", old)
	}
	_, err = s.ReserveRolloutRestart(ctx, drained, gates[1], "echo", target)
	requireHAConflict(t, err)
	stopped := old
	stopped.State, stopped.UpdatedAt = "stopped", time.Now().UTC()
	must(s.UpdateHAApp(ctx, old, stopped))
	must(s.RollHAFunction(ctx, base.ServerID, "echo", previous, target))
	progress, err = s.HARolloutSeats(ctx, base.ServerID)
	must(err)
	if progress[0].DrainedID != drained.ID || progress[0].Step != "start-app" {
		t.Fatal("offline rollback lost drain", progress)
	}
	must(s.RollHAFunction(ctx, base.ServerID, "echo", target, previous))
	retry, err := s.ReserveRolloutRestart(ctx, drained, gates[1], "echo", target)
	must(err)
	if retry.ID != "" {
		t.Fatal("retried old stop")
	}
	a := apps[0]
	a.ID = fmt.Sprintf("%032x", 25400)
	a.State, a.CreatedAt = "starting", time.Now().UTC()
	a.UpdatedAt = a.CreatedAt
	selected := []contracts.HAFunctionVersion{{ServerID: base.ServerID, Name: "echo", SHA256: target, Active: true}}
	must(s.BeginHAAppWithFunctions(ctx, a, ids, writers, selected))
	live := a
	live.State, live.UpdatedAt = "running", time.Now().UTC()
	must(s.UpdateHAApp(ctx, a, live))
	apps[0] = live
	requireHAConflict(t, s.RollHAFunction(ctx, base.ServerID, "echo", previous, target))
	retry, err = s.ReserveRolloutRestart(ctx, drained, gates[1], "echo", target)
	must(err)
	if retry.ID != "" {
		t.Fatal("would stop replacement")
	}
	g := drained
	g.ID, g.State, g.CreatedAt = fmt.Sprintf("%032x", 25401), "starting", time.Now().UTC()
	g.UpdatedAt, g.Apps = g.CreatedAt, []contracts.HAApp{live}
	must(s.BeginHAGateway(ctx, g))
	restored := g
	restored.State, restored.UpdatedAt = "running", time.Now().UTC()
	must(s.UpdateHAGateway(ctx, g, restored))
	gates[0] = restored
	progress, err = s.HARolloutSeats(ctx, base.ServerID)
	must(err)
	if progress[0].DrainedID != "" || progress[0].Step != "verify" {
		t.Fatal("stale resume intent", progress)
	}
	for _, g := range gates {
		for _, state := range []string{"stopping", "stopped"} {
			if g.State == state {
				continue
			}
			next := g
			next.State, next.UpdatedAt = state, time.Now().UTC()
			must(s.UpdateHAGateway(ctx, g, next))
			g = next
		}
	}
	for _, a := range apps {
		for _, state := range []string{"stopping", "stopped"} {
			next := a
			next.State, next.UpdatedAt = state, time.Now().UTC()
			must(s.UpdateHAApp(ctx, a, next))
			a = next
		}
	}
	must(s.SelectHAFunction(ctx, base.ServerID, "echo", previous, target))
}

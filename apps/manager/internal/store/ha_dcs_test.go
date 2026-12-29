package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"supabase-manager/internal/contracts"
)

func readyDCS(t *testing.T, s *Store) (contracts.HADCS, contracts.HATrust, contracts.HAWorkspace) {
	t.Helper()
	server, report, trust := readyTrust(t, s)
	work := workspaceFixture(server, 1)
	if err := s.BeginHATrust(t.Context(), server, report, trust); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginHAWorkspace(t.Context(), server, report, work); err != nil {
		t.Fatal(err)
	}
	trust = moveTrust(t, s, trust, "installed", "verified")
	work = moveWorkspace(t, s, work, "ready", "verified")
	now := time.Now().UTC()
	d := contracts.HADCS{ID: fmt.Sprintf("%032x", 12001), ServerID: server.ID, WorkspaceID: work.ID, TrustID: trust.ID,
		ManifestSHA256: server.ManifestSHA256, State: "starting", CreatedAt: now, UpdatedAt: now}
	for i, m := range server.Members {
		d.Members[i] = contracts.HADCSMember{Seat: m.Seat, NodeID: m.NodeID, State: "pending"}
	}
	return d, trust, work
}
func dcsTransition(d contracts.HADCS, state, progress string) contracts.HADCS {
	d.State, d.UpdatedAt = state, time.Now().UTC()
	if progress != "" {
		for i := range d.Members {
			d.Members[i].State = progress
		}
	}
	return d
}

const dropDCS = dropSeeds + `DROP TRIGGER ha_dcs_pin_workspace;
 DROP TRIGGER ha_dcs_pin_trust;
 DROP TABLE ha_dcs;
 DELETE FROM schema_migrations WHERE version=30;
`

func TestHADCSUpgradeRestartAndStop(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "dcs.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	restart := func() {
		t.Helper()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	d, trust, work := readyDCS(t, s)
	if _, err := s.DB().Exec(dropDCS); err != nil {
		t.Fatal(err)
	}
	restart()
	if _, err := s.HADCS(ctx, d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("migration fabricated a run")
	}
	if err := s.BeginHADCS(ctx, d); err != nil {
		t.Fatal(err)
	}
	pinned := func() {
		t.Helper()
		requireHAConflict(t, s.UpdateHATrust(ctx, trust, trustTransition(trust, "removing", "")))
		requireHAConflict(t, s.UpdateHAWorkspace(ctx, work, workspaceTransition(work, "removing", "")))
		requireHAConflict(t, s.RetireHAServer(ctx, d.ServerID))
	}
	pinned()
	other := d
	other.ID = fmt.Sprintf("%032x", 12002)
	requireHAConflict(t, s.BeginHADCS(ctx, other))
	partial := d
	partial.Members[2].State = "started"
	if err := s.UpdateHADCS(ctx, d, partial); err != nil {
		t.Fatal(err)
	}
	restart()
	if runs, err := s.HADCSs(ctx); err != nil || len(runs) != 1 || runs[0] != partial {
		t.Fatalf("lost startup progress: %v", err)
	}
	running := dcsTransition(partial, "running", "started")
	requireHAConflict(t, s.UpdateHADCS(ctx, d, running))
	requireHAConflict(t, s.UpdateHADCS(ctx, partial, d))
	requireHAConflict(t, s.UpdateHADCS(ctx, partial, dcsTransition(partial, "running", "")))
	if err := s.UpdateHADCS(ctx, partial, running); err != nil {
		t.Fatal(err)
	}
	pinned()
	requireHAConflict(t, s.UpdateHADCS(ctx, running, dcsTransition(running, "stopped", "stopped")))
	stopping := dcsTransition(running, "stopping", "")
	if err := s.UpdateHADCS(ctx, running, stopping); err != nil {
		t.Fatal(err)
	}
	next := stopping
	next.Members[1].State = "stopped"
	if err := s.UpdateHADCS(ctx, stopping, next); err != nil {
		t.Fatal(err)
	}
	restart()
	pinned()
	requireHAConflict(t, s.UpdateHADCS(ctx, next, stopping))
	stopped := dcsTransition(next, "stopped", "stopped")
	requireHAConflict(t, s.UpdateHADCS(ctx, stopping, stopped))
	if err := s.UpdateHADCS(ctx, next, stopped); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.BeginHADCS(ctx, d))
	if rows, err := s.HADCSs(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("stopped run still visible: %v", err)
	}
	moveTrust(t, s, moveTrust(t, s, trust, "removing", ""), "removed", "removed")
	moveWorkspace(t, s, moveWorkspace(t, s, work, "removing", ""), "removed", "removed")
	if err := s.RetireHAServer(ctx, d.ServerID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseHAAllocation(ctx, d.ServerID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HADCS(ctx, d.ID); err != nil || got != stopped {
		t.Fatalf("lost stopped receipt: %v", err)
	}
}

func TestHADCSRejectsChangesAndCanStopAfterRevocation(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	d, _, _ := readyDCS(t, s)
	for _, mutate := range []func(*contracts.HADCS){
		func(x *contracts.HADCS) { x.ID = d.TrustID },
		func(x *contracts.HADCS) { x.ServerID = d.TrustID },
		func(x *contracts.HADCS) { x.WorkspaceID = d.ID },
		func(x *contracts.HADCS) { x.TrustID = d.ID },
		func(x *contracts.HADCS) { x.ManifestSHA256 = "bad" },
		func(x *contracts.HADCS) { x.CreatedAt = time.Time{} },
		func(x *contracts.HADCS) { x.Members[0].Seat = "B" },
		func(x *contracts.HADCS) { x.Members[2].State = "started" },
	} {
		bad := d
		mutate(&bad)
		requireHAConflict(t, s.BeginHADCS(ctx, bad))
	}
	if err := s.BeginHADCS(ctx, d); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"DELETE FROM ha_dcs", "UPDATE ha_dcs SET trust_id=workspace_id", "UPDATE ha_dcs SET state='stopped',a_state='stopped',b_state='stopped',c_state='stopped'"} {
		if _, err := s.DB().Exec(query); err == nil {
			t.Fatal("unprotected mutation", query)
		}
	}
	if err := s.RevokeNode(ctx, "node-b", 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.UpdateHADCS(ctx, d, dcsTransition(d, "running", "started")))
	requireHAConflict(t, s.UpdateHADCS(ctx, d, dcsTransition(d, "stopping", "stopped")))
	stopping := dcsTransition(d, "stopping", "")
	if err := s.UpdateHADCS(ctx, d, stopping); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")); err != nil {
		t.Fatal(err)
	}
	d.ID = fmt.Sprintf("%032x", 12004)
	requireHAConflict(t, s.BeginHADCS(ctx, d))
}

func TestHADCSExpiryMargin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := openTestStore(t)
		d, trust, _ := readyDCS(t, s)
		time.Sleep(time.Until(trust.ExpiresAt.Add(-10 * time.Minute)))
		for _, m := range d.Members {
			if err := s.RecordNodeCapabilities(ctx, m.NodeID, 1, time.Now(), 2); err != nil {
				t.Fatal(err)
			}
		}
		d.CreatedAt, d.UpdatedAt = time.Now().UTC(), time.Now().UTC()
		requireHAConflict(t, s.BeginHADCS(ctx, d))
	})
}

func TestHADCSStartExcludesCleanup(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "race.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	d, trust, _ := readyDCS(t, s)
	results := make(chan error, 2)
	go func() { results <- s.BeginHADCS(ctx, d) }()
	go func() { results <- other.UpdateHATrust(ctx, trust, trustTransition(trust, "removing", "")) }()
	x, y := <-results, <-results
	if x == nil {
		x, y = y, x
	}
	if y != nil || !errors.Is(x, ErrHAConflict) {
		t.Fatalf("expected exactly one winner: %v %v", x, y)
	}
}

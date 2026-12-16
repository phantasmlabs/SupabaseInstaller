package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

const dropReleasePins = `DROP TRIGGER ha_scale_freeze_release;
DROP TRIGGER ha_scale_freeze_active;
DROP TRIGGER ha_scale_retired;
DROP TABLE ha_scale_batches;
DELETE FROM schema_migrations WHERE version=54;
DROP TRIGGER ha_capture_release;
DROP TRIGGER ha_release_stopped;
DROP TRIGGER ha_gateway_release_match;
DROP VIEW ha_desired_releases;
DROP TABLE ha_app_releases;
DROP TABLE ha_release_change;
DELETE FROM schema_migrations WHERE version=43;
`

const dropGatewayMode = `DELETE FROM schema_migrations WHERE version=44;`
const dropStandbys = dropGatewayMode + dropReleasePins + `DROP TRIGGER ha_gateway_pin_apps;
DROP TRIGGER ha_gateway_freeze_apps;
DROP TABLE ha_gateways;
DELETE FROM schema_migrations WHERE version IN (37,39);
DROP TRIGGER ha_app_pin_writers;
DROP TABLE ha_apps;
DELETE FROM schema_migrations WHERE version IN (36,41,48,53);
DROP TRIGGER ha_writer_pin_standbys;
DROP TABLE ha_writers;
DELETE FROM schema_migrations WHERE version=35;
DROP TRIGGER ha_switch_pin_standbys;
DROP TABLE ha_switches;
DELETE FROM schema_migrations WHERE version=34;
DROP TRIGGER ha_standby_pin_primary;
DROP TABLE ha_standbys;
DELETE FROM schema_migrations WHERE version=33;
`

func startingStandbys(t *testing.T) (*Store, contracts.HAPrimary, contracts.HAStandby, contracts.HAStandby) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "standby.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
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
	d, _, _ := readyDCS(t, s)
	seed, _ := readySeed(t, s, d)
	if err := s.BeginHASeed(ctx, seed); err != nil {
		t.Fatal(err)
	}
	final := seed
	final.State, final.UpdatedAt, final.SystemID = "initialized", time.Now().UTC(), "18446744073709551615"
	if err := s.CompleteHASeed(ctx, seed, final); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := contracts.HAPrimary{ID: fmt.Sprintf("%032x", 22001), ServerID: d.ServerID, DCSID: d.ID, SeedID: seed.ID, WorkspaceID: d.WorkspaceID, ManifestSHA256: d.ManifestSHA256, SystemID: final.SystemID, State: "starting", CreatedAt: now, UpdatedAt: now}
	if _, err := s.DB().Exec(dropStandbys); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginHAPrimary(ctx, p); err != nil {
		t.Fatal(err)
	}
	running := p
	running.State, running.UpdatedAt = "running", time.Now().UTC()
	if err := s.UpdateHAPrimary(ctx, p, running); err != nil {
		t.Fatal(err)
	}
	restart()
	now = time.Now().UTC()
	b := contracts.HAStandby{ID: fmt.Sprintf("%032x", 22002), ServerID: d.ServerID, PrimaryID: p.ID, DCSID: d.ID, SeedID: seed.ID, WorkspaceID: d.WorkspaceID, ManifestSHA256: d.ManifestSHA256, SystemID: final.SystemID, State: "starting", CreatedAt: now, UpdatedAt: now, Seat: "B", NodeID: d.Members[1].NodeID}
	for _, change := range []func(*contracts.HAStandby){
		func(v *contracts.HAStandby) { v.Seat = "A" },
		func(v *contracts.HAStandby) { v.Seat = "C" },
		func(v *contracts.HAStandby) { v.PrimaryID = v.ID },
		func(v *contracts.HAStandby) { v.SystemID = "3" },
		func(v *contracts.HAStandby) { v.SeedID = v.DCSID },
		func(v *contracts.HAStandby) { v.ID = d.TrustID },
	} {
		v := b
		change(&v)
		requireHAConflict(t, s.BeginHAStandby(ctx, v))
	}
	if err := s.BeginHAStandby(ctx, b); err != nil {
		t.Fatal(err)
	}
	c := b
	c.ID = fmt.Sprintf("%032x", 22003)
	requireHAConflict(t, s.BeginHAStandby(ctx, c))
	c.Seat, c.NodeID = "C", d.Members[2].NodeID
	if err := s.BeginHAStandby(ctx, c); err != nil {
		t.Fatal(err)
	}
	restart()
	if rows, err := s.HAStandbys(ctx); err != nil || len(rows) != 2 || rows[0] != b || rows[1] != c {
		t.Fatal("lost simultaneous standbys", err)
	}
	return s, running, b, c
}

func TestStandbyMigrationAndPrimaryInterlock(t *testing.T) {
	ctx := t.Context()
	s, running, b, c := startingStandbys(t)
	stopping := running
	stopping.State = "stopping"
	for _, original := range []contracts.HAStandby{b, c} {
		current := original
		for _, state := range []string{"running", "stopping", "stopped"} {
			stopping.UpdatedAt = time.Now().UTC()
			requireHAConflict(t, s.UpdateHAPrimary(ctx, running, stopping))
			next := current
			next.State, next.UpdatedAt = state, time.Now().UTC()
			wrong := next
			wrong.SystemID = "1"
			requireHAConflict(t, s.UpdateHAStandby(ctx, current, wrong))
			if err := s.UpdateHAStandby(ctx, current, next); err != nil {
				t.Fatal(err)
			}
			requireHAConflict(t, s.UpdateHAStandby(ctx, current, next))
			current = next
		}
		requireHAConflict(t, s.BeginHAStandby(ctx, original))
	}
	if rows, err := s.HAStandbys(ctx); err != nil || len(rows) != 0 || rows == nil {
		t.Fatal("stopped standby listed")
	}
	stopping.UpdatedAt = time.Now().UTC()
	if err := s.UpdateHAPrimary(ctx, running, stopping); err != nil {
		t.Fatal(err)
	}
	b.ID = fmt.Sprintf("%032x", 22004)
	requireHAConflict(t, s.BeginHAStandby(ctx, b))
}

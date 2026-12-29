package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

const dropPrimaries = dropStandbys + `DROP TRIGGER ha_primary_pin_dcs;
 DROP TABLE ha_primaries;
 DELETE FROM schema_migrations WHERE version=32;
`

func TestPrimaryJournalPinsQuorumAcrossRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "primary.db")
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
	d, _, _ := readyDCS(t, s)
	seed, running := readySeed(t, s, d)
	if err := s.BeginHASeed(ctx, seed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(dropPrimaries); err != nil {
		t.Fatal(err)
	}
	restart()
	now := time.Now().UTC()
	p := contracts.HAPrimary{ID: fmt.Sprintf("%032x", 19001), ServerID: d.ServerID, DCSID: d.ID, SeedID: seed.ID, WorkspaceID: d.WorkspaceID, ManifestSHA256: d.ManifestSHA256, SystemID: "18446744073709551615", State: "starting", CreatedAt: now, UpdatedAt: now}
	if _, err := s.HAPrimary(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("fabricated run")
	}
	requireHAConflict(t, s.BeginHAPrimary(ctx, p))
	done := seed
	done.State, done.UpdatedAt, done.SystemID = "initialized", time.Now().UTC(), p.SystemID
	if err := s.CompleteHASeed(ctx, seed, done); err != nil {
		t.Fatal(err)
	}
	p.CreatedAt = time.Now().UTC()
	p.UpdatedAt = p.CreatedAt
	wrong := p
	wrong.SystemID = "1"
	requireHAConflict(t, s.BeginHAPrimary(ctx, wrong))
	if err := s.BeginHAPrimary(ctx, p); err != nil {
		t.Fatal(err)
	}
	other := p
	other.ID = fmt.Sprintf("%032x", 19002)
	requireHAConflict(t, s.BeginHAPrimary(ctx, other))
	original := p
	for _, state := range []string{"running", "stopping", "stopped"} {
		restart()
		if rows, err := s.HAPrimaries(ctx); err != nil || len(rows) != 1 || rows[0] != p {
			t.Fatal("lost active operation", err)
		}
		requireHAConflict(t, s.UpdateHADCS(ctx, running, dcsTransition(running, "stopping", "")))
		next := p
		next.State, next.UpdatedAt = state, time.Now().UTC()
		wrong := next
		wrong.SeedID = other.ID
		requireHAConflict(t, s.UpdateHAPrimary(ctx, p, wrong))
		if err := s.UpdateHAPrimary(ctx, p, next); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.UpdateHAPrimary(ctx, p, next))
		p = next
	}
	if rows, err := s.HAPrimaries(ctx); err != nil || len(rows) != 0 || rows == nil {
		t.Fatal("stopped primary still active")
	}
	requireHAConflict(t, s.BeginHAPrimary(ctx, original))
	if got, err := s.HAPrimary(ctx, p.ID); err != nil || got != p {
		t.Fatal("lost stopped record")
	}
	if err := s.UpdateHADCS(ctx, running, dcsTransition(running, "stopping", "")); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.BeginHAPrimary(ctx, other))
}

package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestHAMaintenanceSurvivesRestartAndStop(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "maintenance.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	d, _, _ := readyDCS(t, s)
	seed, running := readySeed(t, s, d)
	id := d.ServerID
	requireHAConflict(t, s.HoldHA(ctx, id, seed.ID))
	if err = s.HoldHA(ctx, id, d.ID); err != nil {
		t.Fatal(err)
	}
	holds, err := s.HAMaintenance(ctx)
	if err != nil || len(holds[id]) != 32 {
		t.Fatal(holds, err)
	}
	stale := holds[id]
	requireHAConflict(t, s.HoldHA(ctx, id, d.ID))
	requireHAConflict(t, s.BeginHASeed(ctx, seed))
	if err = s.ReleaseHAHold(ctx, id, stale); err != nil {
		t.Fatal(err)
	}
	if err = s.HoldHA(ctx, id, d.ID); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.ReleaseHAHold(ctx, id, stale))
	stopping := dcsTransition(running, "stopping", "")
	if err = s.UpdateHADCS(ctx, running, stopping); err != nil {
		t.Fatal(err)
	}
	if err = s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.ID = fmt.Sprintf("%032x", 12111)
	d.CreatedAt = time.Now().UTC()
	d.UpdatedAt = d.CreatedAt
	requireHAConflict(t, s.BeginHADCS(ctx, d))
	holds, err = s.HAMaintenance(ctx)
	if err != nil || holds[id] == stale {
		t.Fatal(holds, err)
	}
	if err = s.ReleaseHAHold(ctx, id, holds[id]); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginHADCS(ctx, d); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.HoldHA(ctx, id, d.ID))
}

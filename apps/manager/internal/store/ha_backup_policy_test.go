package store

import (
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestHABackupPolicy(t *testing.T) {
	s, primary, b, c := startingStandbys(t)
	ctx := t.Context()
	p, err := s.HABackupPolicy(ctx, primary.ServerID)
	if err != nil || p != (HABackupPolicy{ServerID: primary.ServerID, SystemID: primary.SystemID, TimeUTC: "02:00"}) {
		t.Fatal(p, err)
	}
	p.TimeUTC, p.Enabled = "23:59", true
	wrong := p
	wrong.SystemID = "123"
	requireHAConflict(t, s.SaveHABackupPolicy(ctx, wrong))
	wrong = p
	wrong.Revision = 2
	requireHAConflict(t, s.SaveHABackupPolicy(ctx, wrong))
	if err := s.SaveHABackupPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.SaveHABackupPolicy(ctx, p))
	p.Revision++
	var seq int
	var name, path string
	if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.HABackupPolicy(ctx, primary.ServerID)
	if err != nil || got != p {
		t.Fatal(got, err)
	}
	p.Enabled = false
	if err := s.SaveHABackupPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Revision++
	for _, standby := range []contracts.HAStandby{b, c} {
		next := standby
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if err := s.UpdateHAStandby(ctx, standby, next); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.HoldHA(ctx, primary.ServerID, primary.DCSID); err != nil {
		t.Fatal(err)
	}
	_, err = s.HABackupPolicy(ctx, primary.ServerID)
	requireHAConflict(t, err)
	requireHAConflict(t, s.SaveHABackupPolicy(ctx, p))
}

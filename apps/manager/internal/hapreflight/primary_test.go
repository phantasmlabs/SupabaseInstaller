package hapreflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type primaryFixture struct {
	dcsFixture
	p     contracts.HAPrimary
	calls int
}

func (f *primaryFixture) HAPrimaries(context.Context) ([]contracts.HAPrimary, error) {
	return []contracts.HAPrimary{f.p}, nil
}
func (f *primaryFixture) HADCS(context.Context, string) (contracts.HADCS, error) { return f.d, nil }
func (f *primaryFixture) UpdateHAPrimary(_ context.Context, before, after contracts.HAPrimary) error {
	if f.concurrent {
		f.p.State = "running"
	}
	if before != f.p {
		return store.ErrHAConflict
	}
	f.p = after
	return nil
}
func (f *primaryFixture) ApplyHAPrimary(_ context.Context, r contracts.HAPrimaryRequest) error {
	if r.Action != "stop" || r.DCS.Action != "stop" || r.DCS.ID != f.d.ID || r.DCS.Workspace.Seat != "A" || r.ID != f.p.ID || r.SeedID != f.p.SeedID || r.SystemID != f.p.SystemID || r.Password != "" || f.p.State != "stopping" {
		panic("unsafe primary cleanup")
	}
	f.calls++
	if f.offline {
		return errors.New("offline")
	}
	return nil
}

func TestPrimaryInterruptedStartupShutdown(t *testing.T) {
	now := time.Now().UTC()
	f := new(primaryFixture)
	f.server.ID = "server"
	f.server.Members[0].Seat = "A"
	f.saved.ID = "server"
	f.d = contracts.HADCS{ID: "dcs", ServerID: "server", State: "running"}
	f.p = contracts.HAPrimary{ID: "run", DCSID: "dcs", SeedID: "seed", ServerID: "server", SystemID: "1200", State: "starting", CreatedAt: now}
	s := Reservations{Store: f, Agent: f}
	deadline := now.Add(primaryTimeout)
	if s.ReconcilePrimaries(t.Context(), deadline.Add(-1)) != nil || f.calls != 0 {
		t.Fatal("stopped live startup")
	}
	f.concurrent = true
	if !errors.Is(s.ReconcilePrimaries(t.Context(), deadline), ErrPrimaryCleanup) || f.calls != 0 {
		t.Fatal("lost concurrent completion")
	}
	f.concurrent = false
	if s.ReconcilePrimaries(t.Context(), deadline.AddDate(0, 0, 1)) != nil || f.calls != 0 {
		t.Fatal("stopped running database")
	}
	f.p.State = "starting"
	f.offline = true
	if !errors.Is(s.ReconcilePrimaries(t.Context(), deadline), ErrPrimaryCleanup) || f.calls != 1 || f.p.State != "stopping" {
		t.Fatal("lost shutdown intent")
	}
	f.offline = false
	if s.ReconcilePrimaries(t.Context(), deadline) != nil || f.calls != 2 || f.p.State != "stopped" {
		t.Fatal("retry failed")
	}
	if s.stopPrimary(t.Context(), f.p) != nil || f.calls != 2 {
		t.Fatal("repeated confirmed shutdown")
	}
}

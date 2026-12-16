package hapreflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type standbyFixture struct {
	primaryFixture
	b contracts.HAStandby
}

func (f *standbyFixture) HAStandbys(context.Context) ([]contracts.HAStandby, error) {
	return []contracts.HAStandby{f.b}, nil
}
func (f *standbyFixture) UpdateHAStandby(_ context.Context, before, after contracts.HAStandby) error {
	if f.concurrent {
		f.b.State = "running"
	}
	if before != f.b {
		return store.ErrHAConflict
	}
	f.b = after
	return nil
}
func (f *standbyFixture) ApplyHAStandby(_ context.Context, r contracts.HAStandbyRequest) ([]byte, error) {
	if r.Action != "stop" || r.RootKey != nil || r.Password != "" || r.DCS.Workspace.Seat != f.b.Seat || r.DCS.Action != "stop" || r.ID != f.b.ID || r.PrimaryID != f.b.PrimaryID || f.b.State != "stopping" {
		panic("unsafe standby cleanup")
	}
	f.calls++
	if f.offline {
		return nil, errors.New("offline")
	}
	return nil, nil
}
func TestStandbyInterruptedStartAndShutdown(t *testing.T) {
	now := time.Now().UTC()
	f := new(standbyFixture)
	f.server.ID = "server"
	f.server.Members[0].Seat = "A"
	f.server.Members[2].Seat = "C"
	f.saved.ID = "server"
	f.d = contracts.HADCS{ID: "dcs", ServerID: "server", State: "running"}
	f.b = contracts.HAStandby{ID: "run", PrimaryID: "primary", ServerID: "server", DCSID: "dcs", Seat: "C", State: "starting", CreatedAt: now}
	x, err := (Reservations{Store: f}).standbyTargets(t.Context(), f.b)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"probe", "export", "start", "check", "stop"} {
		req := standbyRequest(f.b, x, action)
		if (req.DCS.Workspace.Seat == "A") != (action == "export") || req.RootKey != nil || req.Password != "" {
			t.Fatal("wrong recipient")
		}
	}
	s := Reservations{Store: f, Agent: f}
	deadline := now.Add(standbyTimeout)
	if s.ReconcileStandbys(t.Context(), deadline.Add(-1)) != nil || f.calls != 0 {
		t.Fatal("premature cancellation")
	}
	f.concurrent = true
	if !errors.Is(s.ReconcileStandbys(t.Context(), deadline), ErrStandbyCleanup) || f.calls != 0 {
		t.Fatal("concurrent completion lost")
	}
	f.concurrent = false
	if s.ReconcileStandbys(t.Context(), deadline) != nil || f.calls != 0 {
		t.Fatal("removed live standby")
	}
	f.b.State = "starting"
	f.offline = true
	if !errors.Is(s.ReconcileStandbys(t.Context(), deadline), ErrStandbyCleanup) || f.b.State != "stopping" || f.calls != 1 {
		t.Fatal("lost shutdown intent")
	}
	f.offline = false
	if s.ReconcileStandbys(t.Context(), deadline) != nil || f.b.State != "stopped" || f.calls != 2 {
		t.Fatal("shutdown retry failed")
	}
	if s.stopStandby(t.Context(), f.b) != nil || f.calls != 2 {
		t.Fatal("removed stopped standby twice")
	}
}

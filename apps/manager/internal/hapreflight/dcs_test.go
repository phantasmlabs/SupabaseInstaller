package hapreflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type dcsFixture struct {
	workspaceFixture
	d     contracts.HADCS
	stops [3]int
}

func (f *dcsFixture) HADCSs(context.Context) ([]contracts.HADCS, error) {
	return []contracts.HADCS{f.d}, nil
}
func (f *dcsFixture) HAWorkspace(context.Context, string) (contracts.HAWorkspace, error) {
	return contracts.HAWorkspace{ServerID: "server"}, nil
}
func (f *dcsFixture) HATrust(context.Context, string) (contracts.HATrust, error) {
	return contracts.HATrust{ServerID: "server"}, nil
}
func (f *dcsFixture) UpdateHADCS(_ context.Context, before, after contracts.HADCS) error {
	if f.concurrent {
		f.d.State = "running"
	}
	if f.d != before {
		return store.ErrHAConflict
	}
	f.d = after
	return nil
}
func (f *dcsFixture) ApplyHADCS(_ context.Context, r contracts.HADCSRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Action != "stop" || r.ID != f.d.ID || f.d.State != "stopping" {
		panic("cleanup attempted an unsafe operation")
	}
	f.stops[r.Workspace.Seat[0]-'A']++
	if f.offline && r.Workspace.Seat == "C" {
		return errors.New("offline")
	}
	return nil
}
func TestInterruptedDCSStartup(t *testing.T) {
	now := time.Now()
	f := new(dcsFixture)
	f.server.ID = "server"
	f.saved.ID = "server"
	for i := range f.server.Members {
		f.server.Members[i].Seat = string('A' + rune(i))
	}
	f.d = contracts.HADCS{ID: "op", ServerID: "server", State: "starting", CreatedAt: now}
	s := Reservations{Store: f, Agent: f}
	deadline := now.Add(dcsTimeout)
	if s.ReconcileDCS(t.Context(), deadline.Add(-1)) != nil || f.stops != [3]int{} {
		t.Fatal("stopped a live startup")
	}
	f.concurrent = true
	if !errors.Is(s.ReconcileDCS(t.Context(), deadline), ErrDCSCleanup) || f.stops != [3]int{} {
		t.Fatal("concurrent completion lost")
	}
	f.concurrent = false
	if s.ReconcileDCS(t.Context(), deadline.AddDate(1, 0, 0)) != nil || f.stops != [3]int{} {
		t.Fatal("expired a running quorum")
	}
	f.d.State = "starting"
	f.offline = true
	if !errors.Is(s.ReconcileDCS(t.Context(), deadline), ErrDCSCleanup) || f.stops != [3]int{1, 1, 1} || f.d.State != "stopping" {
		t.Fatal("lost partial stops")
	}
	f.offline = false
	if s.ReconcileDCS(t.Context(), deadline) != nil || f.stops != [3]int{1, 1, 2} || f.d.State != "stopped" {
		t.Fatal("incorrect shutdown retry")
	}
}

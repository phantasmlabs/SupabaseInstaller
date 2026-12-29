package hapreflight

import (
	"context"
	"errors"
	"testing"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type shutdownFixture struct {
	primaryFixture
	job       store.HAShutdown
	confirmed bool
}

func (f *shutdownFixture) RequestHAShutdown(_ context.Context, j store.HAShutdown) error {
	if j != f.job {
		return store.ErrHAConflict
	}
	f.confirmed = true
	return nil
}
func (f *shutdownFixture) PendingHAShutdowns(context.Context) ([]store.HAShutdown, error) {
	if f.confirmed && f.d.State != "stopped" {
		return []store.HAShutdown{f.job}, nil
	}
	return nil, nil
}
func (f *shutdownFixture) NextHAShutdown(_ context.Context, j store.HAShutdown) (string, string, error) {
	if !f.confirmed || j != f.job {
		return "", "", store.ErrHAConflict
	}
	if f.p.State != "stopped" {
		return "primary", f.p.ID, nil
	}
	if f.d.State != "stopped" {
		return "dcs", f.d.ID, nil
	}
	return "done", f.d.ID, nil
}
func (f *shutdownFixture) HAPrimary(_ context.Context, id string) (contracts.HAPrimary, error) {
	if id != f.p.ID {
		return contracts.HAPrimary{}, store.ErrNotFound
	}
	return f.p, nil
}
func TestShutdownResumesAfterLostPrimaryReceipt(t *testing.T) {
	ctx := t.Context()
	f := &shutdownFixture{job: store.HAShutdown{Server: "server", Hold: "hold", Run: "dcs"}}
	f.server.ID, f.saved.ID = "server", "server"
	for i := range f.server.Members {
		f.server.Members[i].Seat = string('A' + rune(i))
	}
	f.d = contracts.HADCS{ID: "dcs", ServerID: "server", State: "running"}
	f.p = contracts.HAPrimary{ID: "run", DCSID: "dcs", SeedID: "seed", ServerID: "server", SystemID: "1200", State: "running"}
	s := Reservations{Store: f, Agent: f}
	if s.ReconcileShutdowns(ctx) != nil || f.calls != 0 {
		t.Fatal("maintenance alone stopped services")
	}
	if !errors.Is(s.Shutdown(ctx, store.HAShutdown{}), store.ErrHAConflict) || f.calls != 0 {
		t.Fatal("wrong hold accepted")
	}
	f.offline = true
	if !errors.Is(s.Shutdown(ctx, f.job), ErrShutdownPending) || f.p.State != "stopping" || f.d.State != "running" || f.calls != 1 || f.stops != [3]int{} {
		t.Fatal("stopped quorum before Patroni receipt")
	}
	f.offline = false
	resumed := Reservations{Store: f, Agent: f}
	if resumed.ReconcileShutdowns(ctx) != nil || f.d.State != "stopped" || f.calls != 2 || f.stops != [3]int{1, 1, 1} {
		t.Fatal(f.calls, f.stops, f.d.State)
	}
	if resumed.Shutdown(ctx, f.job) != nil || f.calls != 2 || f.stops != [3]int{1, 1, 1} {
		t.Fatal("replayed completed stops")
	}
}

type cleanupFixture struct {
	*trustFixture
	job        store.HAShutdown
	authorized bool
}

func (f *cleanupFixture) RequestHARuntimeCleanup(_ context.Context, j store.HAShutdown) error {
	if j != f.job {
		return store.ErrHAConflict
	}
	f.authorized = true
	return nil
}
func (f *cleanupFixture) PendingHAShutdowns(context.Context) ([]store.HAShutdown, error) {
	if f.authorized && f.op.State != "removed" {
		return []store.HAShutdown{f.job}, nil
	}
	return nil, nil
}
func (f *cleanupFixture) NextHAShutdown(_ context.Context, j store.HAShutdown) (string, string, error) {
	if !f.authorized || j != f.job {
		return "", "", store.ErrHAConflict
	}
	if f.op.State != "removed" {
		return "trust", f.op.ID, nil
	}
	return "done", j.Run, nil
}
func (f *cleanupFixture) HATrust(_ context.Context, id string) (contracts.HATrust, error) {
	if id != f.op.ID {
		return contracts.HATrust{}, store.ErrHAConflict
	}
	return f.op, nil
}
func TestRuntimeCleanupRetriesOnlyLostSeat(t *testing.T) {
	f := &cleanupFixture{trustFixture: newTrustFixture(t)}
	f.job = store.HAShutdown{Server: f.server.ID, Hold: "hold", Run: "run"}
	f.op.State = "installed"
	for i := range f.op.Members {
		f.op.Members[i].State = "verified"
	}
	f.failC = true
	s := Reservations{Store: f, Agent: f}
	if err := s.CleanupRuntime(t.Context(), store.HAShutdown{}); !errors.Is(err, store.ErrHAConflict) || f.calls != [3]int{} {
		t.Fatal("unconfirmed cleanup", err)
	}
	if err := s.CleanupRuntime(t.Context(), f.job); !errors.Is(err, ErrShutdownPending) || f.op.State != "removing" || f.calls != [3]int{1, 1, 1} {
		t.Fatal("missing pending state", err, f.calls)
	}
	f.failC = false
	restarted := Reservations{Store: f, Agent: f}
	if err := restarted.ReconcileShutdowns(t.Context()); err != nil || f.op.State != "removed" || f.calls != [3]int{1, 1, 2} {
		t.Fatal("failed to resume cleanup", err, f.calls)
	}
	if err := restarted.CleanupRuntime(t.Context(), f.job); err != nil || f.calls != [3]int{1, 1, 2} {
		t.Fatal("cleanup replay", err, f.calls)
	}
}

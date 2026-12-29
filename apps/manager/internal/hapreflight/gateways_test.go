package hapreflight

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type gatewayFixture struct {
	*appFixture
	gateway             contracts.HAGateway
	sibling             contracts.HAGateway
	ops                 []string
	loseStart, loseStop bool
}

func newGatewayFixture(t *testing.T) (*gatewayFixture, Reservations) {
	t.Helper()
	base, s := newWriterFixture()
	a, _, err := s.StartWriter(t.Context(), base.server.ID, "A")
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.ID, b.Seat = "proxy-b", "B"
	f := &gatewayFixture{appFixture: &appFixture{routeFixture: &routeFixture{writerFixture: base, rows: []contracts.HAWriter{b, a}}}}
	f.server.Members[2].Replicas = map[string]int{"postgrest": 2, "functions": 3}
	f.saved.Plan.Services = []contracts.HAServicePlan{{Name: "postgrest", Pool: 9}}
	f.app = contracts.HAApp{ID: "app", Seat: "C", NodeID: f.server.Members[2].NodeID, ServerID: f.server.ID, PrimaryID: a.PrimaryID, DCSID: a.DCSID, SeedID: a.SeedID, SystemID: a.SystemID, Rest: 2, Functions: 3, State: "running", CreatedAt: time.Now().UTC()}
	s.Store, s.Agent = f, f
	return f, s
}

func (f *gatewayFixture) HAGateway(_ context.Context, id string) (contracts.HAGateway, error) {
	if f.gateway.ID != id {
		return contracts.HAGateway{}, store.ErrNotFound
	}
	return f.gateway, nil
}

func (f *gatewayFixture) HAGateways(context.Context) ([]contracts.HAGateway, error) {
	var rows []contracts.HAGateway
	for _, g := range []contracts.HAGateway{f.sibling, f.gateway} {
		if g.ID != "" && g.State != "stopped" {
			rows = append(rows, g)
		}
	}
	return rows, nil
}

func (f *gatewayFixture) BeginHAGateway(_ context.Context, g contracts.HAGateway) error {
	if g.State != "starting" || !slices.Equal(g.Apps, []contracts.HAApp{f.app}) {
		return store.ErrHAConflict
	}
	f.gateway = g
	return nil
}

func (f *gatewayFixture) UpdateHAGateway(_ context.Context, before, after contracts.HAGateway) error {
	if !reflect.DeepEqual(before, f.gateway) {
		return store.ErrHAConflict
	}
	f.gateway = after
	return nil
}

func (f *gatewayFixture) ApplyHAGateway(_ context.Context, q contracts.HAGatewayRequest) error {
	if q.Action == "probe" && !q.PerSeat || q.Action != "probe" && q.PerSeat != f.gateway.PerSeat {
		panic("incorrect gateway layout")
	}
	if q.App.ID != "app" || q.App.StandbyID != "runC" || q.App.Password != "" || q.App.JWTSecret != "" || len(q.Apps) != 1 || q.Apps[0].ID != "app" || q.Action != "probe" && q.ID != f.gateway.ID {
		panic("wrong gateway RPC")
	}
	f.ops = append(f.ops, q.Action)
	if q.Action == "stop" {
		if f.gateway.State != "stopping" || q.App.Action != "stop" || q.App.DCS.Action != "stop" {
			panic("unsafe gateway stop")
		}
		if f.loseStop {
			return errors.New("unreachable")
		}
	} else {
		if q.App.Action != "check" || q.App.DCS.Action != "check" {
			panic("expected check")
		}
		if q.Action == "start" {
			if f.gateway.State != "starting" {
				panic("unreserved gateway")
			}
			if f.loseStart {
				return errors.New("lost receipt")
			}
		}
	}
	return nil
}

func TestGatewaySnapshotLifecycle(t *testing.T) {
	ctx := t.Context()
	f, s := newGatewayFixture(t)
	if _, _, err := s.StartGateway(ctx, f.server.ID, "A"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal(err)
	}
	g, created, err := s.StartGateway(ctx, f.server.ID, "C")
	if err != nil || !created || !g.PerSeat || g.State != "running" || !slices.Equal(f.ops, []string{"probe", "start", "check"}) {
		t.Fatal(err, f.ops)
	}
	if got, created, err := s.StartGateway(ctx, f.server.ID, "C"); err != nil || created || !reflect.DeepEqual(g, got) {
		t.Fatal(err)
	}
	f.app.ID = "replacement"
	f.app.State = "stopping"
	if _, err := s.VerifyGateway(ctx, g.ID); !errors.Is(err, ErrGatewayChanged) {
		t.Fatal(err)
	}
	f.rows = nil
	f.expires = time.Now().Add(-time.Hour)
	f.operation.State = "switching"
	for range 2 {
		if err := s.StopGateway(ctx, g.ID); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(f.ops, []string{"probe", "start", "check", "check", "stop"}) {
		t.Fatal(f.ops)
	}
}
func TestGatewayReconcileLostReceipts(t *testing.T) {
	ctx := t.Context()
	f, s := newGatewayFixture(t)
	f.loseStart, f.loseStop = true, true
	if _, _, err := s.StartGateway(ctx, f.server.ID, "C"); !errors.Is(err, ErrGatewayCleanup) || f.gateway.State != "stopping" {
		t.Fatal(err)
	}
	f.loseStop = false
	if err := s.ReconcileGateways(ctx, time.Now()); err != nil || f.gateway.State != "stopped" {
		t.Fatal(err)
	}
	f.gateway.State = "starting"
	deadline := f.gateway.CreatedAt.Add(gatewayTimeout)
	if err := s.ReconcileGateways(ctx, deadline.Add(-1)); err != nil || f.gateway.State != "starting" {
		t.Fatal(err)
	}
	if err := s.ReconcileGateways(ctx, deadline); err != nil || f.gateway.State != "stopped" {
		t.Fatal(err)
	}
}

func TestGatewaySeatSelectionAndLegacyShutdown(t *testing.T) {
	ctx := t.Context()
	f, s := newGatewayFixture(t)
	f.sibling = contracts.HAGateway{ID: "sibling", Seat: "A", ServerID: f.server.ID, PrimaryID: f.app.PrimaryID, State: "running"}
	if _, _, err := s.StartGateway(ctx, f.server.ID, "C"); !errors.Is(err, store.ErrHAConflict) || len(f.ops) != 0 {
		t.Fatal("legacy singleton allowed sibling", err)
	}
	f.sibling.PerSeat = true
	g, created, err := s.StartGateway(ctx, f.server.ID, "C")
	if err != nil || !created || !g.PerSeat || g.Seat != "C" {
		t.Fatal("seat C startup failed", err)
	}
	if again, created, err := s.StartGateway(ctx, f.server.ID, "C"); err != nil || created || again.ID != g.ID {
		t.Fatal("same seat not recovered", err)
	}
	if err := s.StopGateway(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Store.HAGateways(ctx)
	if err != nil || len(rows) != 1 || rows[0].ID != "sibling" {
		t.Fatal("sibling changed", err)
	}
	// Upgraded Managers continue verifying and cleaning up the old identity.
	f.sibling = contracts.HAGateway{}
	f.gateway = g
	f.gateway.PerSeat = false
	if checked, created, err := s.StartGateway(ctx, f.server.ID, "C"); err != nil || created || checked.PerSeat {
		t.Fatal("legacy identity lost", err)
	}
	if err := s.StopGateway(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
}

func TestLocalGatewayModeIsPinned(t *testing.T) {
	f, s := newGatewayFixture(t)
	ctx := t.Context()
	g, created, err := s.StartLocalGateway(ctx, f.server.ID, "C")
	if err != nil || !created || !g.LocalOnly || len(g.Apps) != 1 || g.Apps[0].Seat != "C" {
		t.Fatalf("local start: %+v %v", g, err)
	}
	if _, _, err := s.StartGateway(ctx, f.server.ID, "C"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatalf("converted running gateway: %v", err)
	}
	if got, created, err := s.StartLocalGateway(ctx, f.server.ID, "C"); err != nil || created || !reflect.DeepEqual(g, got) {
		t.Fatalf("local retry: %+v %v", got, err)
	}
}

type drainFixture struct {
	*gatewayFixture
	reserved bool
}

func (f *drainFixture) HAGateway(ctx context.Context, id string) (contracts.HAGateway, error) {
	if f.sibling.ID == id {
		return f.sibling, nil
	}
	return f.gatewayFixture.HAGateway(ctx, id)
}
func (f *drainFixture) ReserveRolloutDrain(_ context.Context, g, peer contracts.HAGateway, name, target string) (contracts.HAGateway, error) {
	if !reflect.DeepEqual(g, f.sibling) || !reflect.DeepEqual(peer, f.gateway) || name != "echo" || target != "reviewed" || !slices.Equal(f.ops, []string{"check"}) {
		return contracts.HAGateway{}, store.ErrHAConflict
	}
	f.reserved = true
	f.sibling.State = "stopping"
	return f.sibling, nil
}
func (f *drainFixture) ApplyHAGateway(ctx context.Context, q contracts.HAGatewayRequest) error {
	if q.ID == f.sibling.ID {
		if !f.reserved || q.Action != "stop" || q.App.ID != "app-a" {
			panic("unreserved drain")
		}
		f.ops = append(f.ops, "stop")
		if f.loseStop {
			return errors.New("lost stop")
		}
		return nil
	}
	return f.gatewayFixture.ApplyHAGateway(ctx, q)
}
func (f *drainFixture) UpdateHAGateway(_ context.Context, before, after contracts.HAGateway) error {
	if !reflect.DeepEqual(before, f.sibling) || before.State != "stopping" || after.State != "stopped" {
		return store.ErrHAConflict
	}
	f.sibling = after
	return nil
}

func TestDrainRolloutGate(t *testing.T) {
	ctx := t.Context()
	base, s := newGatewayFixture(t)
	peer, _, err := s.StartLocalGateway(ctx, base.server.ID, "C")
	if err != nil {
		t.Fatal(err)
	}
	f := &drainFixture{gatewayFixture: base}
	s.Store, s.Agent = f, f
	f.server.Members[0].Replicas = f.server.Members[2].Replicas
	a := f.app
	a.Seat, a.NodeID, a.ID = "A", f.server.Members[0].NodeID, "app-a"
	f.sibling = peer
	f.sibling.ID, f.sibling.Seat, f.sibling.NodeID, f.sibling.Apps = "gateway-a", "A", a.NodeID, []contracts.HAApp{a}
	f.ops = nil
	drain := func() error { return s.DrainRolloutGate(ctx, f.server.ID, f.sibling.ID, "echo", "reviewed") }
	f.offline = true
	if !errors.Is(drain(), store.ErrHAConflict) || f.reserved {
		t.Fatal("drained despite failed peer")
	}
	f.offline = false
	f.loseStop = true
	if err := drain(); !errors.Is(err, ErrGatewayCleanup) || f.sibling.State != "stopping" {
		t.Fatalf("missing pending stop: %v, %v", err, f.ops)
	}
	f.loseStop = false
	if err := s.ReconcileGateways(ctx, time.Now()); err != nil || f.sibling.State != "stopped" || !reflect.DeepEqual(f.gateway, peer) {
		t.Fatal("failed to reconcile", err)
	}
}

package hapreflight

import (
	"context"
	"errors"
	"testing"

	"supabase-manager/internal/contracts"
)

type gatewayReportFixture struct {
	*gatewayFixture
	apps   []contracts.HAApp
	change bool
}

func (f *gatewayReportFixture) HAApps(context.Context) ([]contracts.HAApp, error)        { return f.apps, nil }
func (f *gatewayReportFixture) ApplyHAApp(context.Context, contracts.HAAppRequest) error { return nil }
func (f *gatewayReportFixture) ApplyHAGateway(_ context.Context, q contracts.HAGatewayRequest) error {
	if q.Action != "check" || !q.PerSeat {
		panic("unexpected gateway mutation")
	}
	if f.change {
		f.gateway.State = "stopping"
	}
	if q.App.DCS.Workspace.Seat == "A" {
		return errors.New("lost gateway")
	}
	return nil
}
func TestGatewayReportPreservesPartialResultsOnlyForStableMembership(t *testing.T) {
	base, s := newGatewayFixture(t)
	a := base.app
	a.ID, a.Seat, a.NodeID = "app-a", "A", base.server.Members[0].NodeID
	base.server.Members[0].Replicas = base.server.Members[2].Replicas
	f := &gatewayReportFixture{gatewayFixture: base, apps: []contracts.HAApp{a, base.app}}
	s.Store, s.Agent = f, f
	row := func(v contracts.HAApp) contracts.HAGateway {
		return contracts.HAGateway{ID: "gw-" + v.Seat, PrimaryID: v.PrimaryID, ServerID: v.ServerID, PerSeat: true, Seat: v.Seat, NodeID: v.NodeID, State: "running", Apps: f.apps}
	}
	f.gateway, f.sibling = row(a), row(base.app)
	report, err := s.GatewayRoutes(t.Context(), a.PrimaryID)
	if err != nil || len(report.Routes) != 2 || report.Routes[0].Verified || !report.Routes[1].Verified || report.CheckedAt.IsZero() {
		t.Fatal(report, err)
	}
	f.change = true
	report, err = s.GatewayRoutes(t.Context(), a.PrimaryID)
	if !errors.Is(err, ErrGatewayChanged) || len(report.Routes) != 0 {
		t.Fatal("accepted stale observation")
	}
}

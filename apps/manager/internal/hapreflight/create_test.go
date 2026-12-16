package hapreflight

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type creationFixture struct {
	ReservationStore
	calls                                    []string
	primaries                                []contracts.HAPrimary
	apps                                     []contracts.HAApp
	failStandby, failedRoute, held, switched bool
}

func (f *creationFixture) HAMaintenanceStatus(context.Context) (store.HAMaintenanceStatus, error) {
	var status store.HAMaintenanceStatus
	if f.held {
		status.Holds = map[string]string{"bee": "hold"}
	}
	return status, nil
}
func (f *creationFixture) HASwitches(context.Context) ([]contracts.HASwitch, error) {
	if f.switched {
		return []contracts.HASwitch{{ServerID: "bee", State: "switching"}}, nil
	}
	return nil, nil
}
func (f *creationFixture) HAPrimaries(context.Context) ([]contracts.HAPrimary, error) {
	return f.primaries, nil
}
func (f *creationFixture) PrepareWorkspace(context.Context, string) (contracts.HAWorkspace, bool, error) {
	f.calls = append(f.calls, "workspace")
	return contracts.HAWorkspace{ID: "workspace", State: "ready"}, true, nil
}
func (f *creationFixture) InstallTrust(context.Context, string) (contracts.HATrust, bool, error) {
	f.calls = append(f.calls, "trust")
	return contracts.HATrust{ID: "trust", State: "installed", ExpiresAt: time.Now().Add(time.Hour)}, true, nil
}
func (f *creationFixture) StartDCS(context.Context, string) (contracts.HADCS, bool, error) {
	f.calls = append(f.calls, "dcs")
	return contracts.HADCS{ID: "dcs", WorkspaceID: "workspace", TrustID: "trust", State: "running", ManifestSHA256: "manifest"}, true, nil
}
func (f *creationFixture) InitializeSeed(context.Context, string) (contracts.HASeed, bool, error) {
	f.calls = append(f.calls, "seed")
	return contracts.HASeed{State: "initialized"}, true, nil
}
func (f *creationFixture) StartPrimary(context.Context, string) (contracts.HAPrimary, bool, error) {
	f.calls = append(f.calls, "primary")
	f.primaries = []contracts.HAPrimary{{ID: "primary", DCSID: "dcs", ServerID: "bee", State: "running"}}
	return f.primaries[0], true, nil
}
func (f *creationFixture) StartStandby(_ context.Context, id, seat string) (contracts.HAStandby, bool, error) {
	f.calls = append(f.calls, "standby"+seat)
	if seat == "C" && f.failStandby {
		return contracts.HAStandby{}, false, ErrStandbyChanged
	}
	return contracts.HAStandby{Seat: seat, State: "running"}, true, nil
}
func (f *creationFixture) StartWriter(_ context.Context, id, seat string) (contracts.HAWriter, bool, error) {
	f.calls = append(f.calls, "writer"+seat)
	return contracts.HAWriter{Seat: seat, State: "running"}, true, nil
}
func (f *creationFixture) HAGateways(context.Context) ([]contracts.HAGateway, error) {
	if f.failedRoute {
		return []contracts.HAGateway{{ServerID: "bee"}}, nil
	}
	return nil, nil
}
func (f *creationFixture) AppRoutes(context.Context, string) ([]contracts.HAApp, error) {
	f.calls = append(f.calls, "existingApps")
	return f.apps, nil
}
func (f *creationFixture) StartApps(_ context.Context, id, seats string) ([]contracts.HAApp, error) {
	f.calls = append(f.calls, "apps"+seats)
	f.apps = nil
	for _, seat := range seats {
		f.apps = append(f.apps, contracts.HAApp{ServerID: id, State: "running", PrimaryID: "primary", Seat: string(seat), Rest: 1, Functions: 1})
	}
	return f.apps, nil
}
func (f *creationFixture) StartGateway(_ context.Context, id, seat string) (contracts.HAGateway, bool, error) {
	f.calls = append(f.calls, "gate"+seat)
	return contracts.HAGateway{ServerID: id, State: "running", ID: seat, PrimaryID: "primary", Seat: seat, PerSeat: true, Apps: f.apps}, true, nil
}
func (f *creationFixture) GatewayRoutes(context.Context, string) (GatewayReport, error) {
	f.calls = append(f.calls, "routes")
	return GatewayReport{PrimaryID: "primary", Routes: []GatewayRoute{{ID: "A", Seat: "A", Verified: true}, {ID: "C", Seat: "C", Verified: !f.failedRoute}}}, nil
}

func TestPrivateClusterCreation(t *testing.T) {
	t.Setenv("HA_APP_SERVICES", "")
	ctx := context.Background()
	server := contracts.HAServer{ID: "bee", ManifestSHA256: "manifest"}
	for i, seat := range "ABC" {
		m := &server.Members[i]
		m.Seat = string(seat)
		if seat != 'B' {
			m.Replicas = map[string]int{"postgrest": 1, "functions": 1, "gateway": 1}
			m.Ports = map[string]int{"writer": 5432}
		}
	}
	seats, err := privateSeats(server)
	if err != nil {
		t.Fatal(err)
	}
	f := &creationFixture{failStandby: true}
	run := func() (string, error) { return startPrivateCluster(ctx, f, f, server, seats) }
	if step, err := run(); err == nil || step != "standby C" || !slices.Equal(f.calls, []string{"workspace", "trust", "dcs", "seed", "primary", "standbyB", "standbyC"}) {
		t.Fatalf("unexpected interruption %v %v %v", step, err, f.calls)
	}
	f.failStandby = false
	f.calls = nil
	if step, err := run(); err != nil || !slices.Equal(f.calls, []string{"workspace", "trust", "dcs", "primary", "standbyB", "standbyC", "writerA", "writerC", "appsAC", "gateA", "gateC", "routes"}) {
		t.Fatalf("unexpected resume %v %v %v", step, err, f.calls)
	}
	f.calls = nil
	f.failedRoute = true
	if _, err := run(); !errors.Is(err, ErrGatewayChanged) {
		t.Fatal("accepted partial gateway readiness")
	}
	if !slices.Contains(f.calls, "existingApps") || slices.Contains(f.calls, "appsAC") {
		t.Fatal("restarted applications behind an existing gateway")
	}
	f.held = true
	if err := creationAllowed(ctx, f, "bee"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("maintenance hold ignored")
	}
	f.held = false
	f.switched = true
	if err := creationAllowed(ctx, f, "bee"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("active switch ignored")
	}
	server.Members[2].Replicas["gateway"] = 0
	if _, err := privateSeats(server); err == nil {
		t.Fatal("single gateway accepted")
	}
}

package hapreflight

import (
	"context"
	"slices"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

// Each step commits its own durable receipt. Repeating the request reuses the
// same identity and verifies completed steps. A disconnect never authorizes
// another start in the background or an automatic teardown of retained data.
func (s Reservations) CreatePrivateCluster(ctx context.Context, id, slug string) (string, error) {
	a, err := s.Store.HAAllocation(ctx, id)
	if err != nil {
		return "allocation", err
	}
	preview, err := habootstrap.NewServer(a, slug, time.Now().UTC())
	if err != nil || a.Plan.SourceProjectID != "" || a.Plan.RecoveryPointID != "" {
		return "allocation", store.ErrHAConflict
	}
	seats, err := privateSeats(preview)
	if err != nil {
		return "placement", err
	}
	if err := creationAllowed(ctx, s.Store, id); err != nil {
		return "maintenance", err
	}
	server, _, err := s.PrepareServer(ctx, id, slug)
	if err != nil {
		return "identity", err
	}
	if err := habootstrap.ValidateServer(server, a); err != nil {
		return "identity", store.ErrHAConflict
	}
	if _, err := s.VerifyServer(ctx, id); err != nil {
		return "manifest", err
	}
	return startPrivateCluster(ctx, resumeRuntime{s}, s.Store, server, seats)
}

type creationSeats struct {
	apps              string
	gateways, writers []string
}

func privateSeats(server contracts.HAServer) (creationSeats, error) {
	var seats creationSeats
	for _, m := range server.Members {
		r := m.Replicas
		if m.Ports["writer"] > 0 {
			seats.writers = append(seats.writers, m.Seat)
		}
		if r["postgrest"] == 0 && r["functions"] == 0 && r["gateway"] == 0 {
			continue
		}
		if r["postgrest"] < 1 || r["functions"] < 1 || r["gateway"] > 1 {
			return seats, store.ErrHAConflict
		}
		seats.apps += m.Seat
		if r["gateway"] == 1 {
			seats.gateways = append(seats.gateways, m.Seat)
		}
	}
	if len(seats.writers) < 2 || len(seats.gateways) < 2 {
		return seats, store.ErrHAConflict
	}
	return seats, nil
}

func creationAllowed(ctx context.Context, db ReservationStore, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	status, err := db.HAMaintenanceStatus(ctx)
	if err != nil {
		return err
	}
	if status.Holds[id] != "" {
		return store.ErrHAConflict
	}
	changes, err := db.HASwitches(ctx)
	if err != nil {
		return err
	}
	for _, change := range changes {
		if change.ServerID == id && change.State != "closed" {
			return store.ErrHAConflict
		}
	}
	return nil
}

type creationRuntime interface {
	PrepareWorkspace(context.Context, string) (contracts.HAWorkspace, bool, error)
	InstallTrust(context.Context, string) (contracts.HATrust, bool, error)
	StartDCS(context.Context, string) (contracts.HADCS, bool, error)
	InitializeSeed(context.Context, string) (contracts.HASeed, bool, error)
	StartPrimary(context.Context, string) (contracts.HAPrimary, bool, error)
	StartStandby(context.Context, string, string) (contracts.HAStandby, bool, error)
	StartWriter(context.Context, string, string) (contracts.HAWriter, bool, error)
	AppRoutes(context.Context, string) ([]contracts.HAApp, error)
	StartApps(context.Context, string, string) ([]contracts.HAApp, error)
	StartGateway(context.Context, string, string) (contracts.HAGateway, bool, error)
	GatewayRoutes(context.Context, string) (GatewayReport, error)
}

func startPrivateCluster(ctx context.Context, runtime creationRuntime, db ReservationStore, server contracts.HAServer, seats creationSeats) (string, error) {
	id := server.ID
	workspace, _, err := runtime.PrepareWorkspace(ctx, id)
	if err != nil {
		return "workspace", err
	}
	trust, _, err := runtime.InstallTrust(ctx, id)
	if err != nil {
		return "certificates", err
	}
	if !trust.ExpiresAt.After(time.Now().Add(10 * time.Minute)) {
		return "certificates", store.ErrHAConflict
	}
	dcs, _, err := runtime.StartDCS(ctx, id)
	if err != nil {
		return "etcd", err
	}
	if dcs.WorkspaceID != workspace.ID || dcs.TrustID != trust.ID || dcs.ManifestSHA256 != server.ManifestSHA256 || dcs.State != "running" {
		return "etcd", store.ErrHAConflict
	}
	primaries, err := db.HAPrimaries(ctx)
	if err != nil {
		return "primary", err
	}
	// Never perform offline initialization or verification on an active primary.
	if !slices.ContainsFunc(primaries, func(p contracts.HAPrimary) bool { return p.ServerID == id }) {
		if _, _, err := runtime.InitializeSeed(ctx, id); err != nil {
			return "database initialization", err
		}
	}
	primary, _, err := runtime.StartPrimary(ctx, id)
	if err != nil {
		return "primary", err
	}
	if primary.DCSID != dcs.ID || primary.ServerID != id || primary.State != "running" {
		return "primary", store.ErrHAConflict
	}
	for _, seat := range []string{"B", "C"} {
		if _, _, err := runtime.StartStandby(ctx, id, seat); err != nil {
			return "standby " + seat, err
		}
	}
	for _, seat := range seats.writers {
		if _, _, err := runtime.StartWriter(ctx, id, seat); err != nil {
			return "writer proxy " + seat, err
		}
	}
	if err := creationAllowed(ctx, db, id); err != nil {
		return "applications", err
	}
	// A gateway pins an immutable app snapshot. If it exists, never fill a
	// missing seat behind its back or overwrite a rollout in progress.
	existing, err := db.HAGateways(ctx)
	if err != nil {
		return "gateway inventory", err
	}
	var apps []contracts.HAApp
	if slices.ContainsFunc(existing, func(g contracts.HAGateway) bool { return g.ServerID == id }) {
		apps, err = runtime.AppRoutes(ctx, primary.ID)
	} else {
		apps, err = runtime.StartApps(ctx, id, seats.apps)
	}
	if err != nil {
		return "applications", err
	}
	if len(apps) != len(seats.apps) || checkBatchServices(server, apps) != nil {
		return "applications", ErrAppChanged
	}
	for i, a := range apps {
		if a.ServerID != id || a.State != "running" || a.PrimaryID != primary.ID || a.Seat != string(seats.apps[i]) {
			return "applications", ErrAppChanged
		}
		replicas := server.Members[a.Seat[0]-'A'].Replicas
		if a.Rest != replicas["postgrest"] || a.Functions != replicas["functions"] {
			return "applications", ErrAppChanged
		}
	}
	gateways := map[string]string{}
	for _, seat := range seats.gateways {
		g, _, err := runtime.StartGateway(ctx, id, seat)
		if err != nil {
			return "gateway " + seat, err
		}
		if g.ServerID != id || g.State != "running" || g.Seat != seat || !g.PerSeat || g.LocalOnly || g.PrimaryID != primary.ID || !slices.Equal(g.Apps, apps) {
			return "gateway " + seat, ErrGatewayChanged
		}
		gateways[seat] = g.ID
	}
	routes, err := runtime.GatewayRoutes(ctx, primary.ID)
	if err != nil {
		return "gateway checks", err
	}
	for _, r := range routes.Routes {
		if !r.Verified || r.ID == "" || gateways[r.Seat] != r.ID {
			return "gateway checks", ErrGatewayChanged
		}
		delete(gateways, r.Seat)
	}
	if len(gateways) != 0 || routes.PrimaryID != primary.ID {
		return "gateway checks", ErrGatewayChanged
	}
	return "final checks", creationAllowed(ctx, db, id)
}

// Once etcd has used its directory the empty-workspace RPC is deliberately
// invalid. Reuse its pinned receipt; StartDCS rechecks the directory owner,
// workspace and certificate generation on every Agent before starting.
type resumeRuntime struct{ Reservations }

func (s resumeRuntime) PrepareWorkspace(ctx context.Context, id string) (contracts.HAWorkspace, bool, error) {
	work, err := s.Store.HAWorkspaces(ctx)
	if err != nil {
		return contracts.HAWorkspace{}, false, err
	}
	for _, w := range work {
		if w.ServerID == id && w.State == "ready" {
			return w, false, nil
		}
	}
	return s.Reservations.PrepareWorkspace(ctx, id)
}

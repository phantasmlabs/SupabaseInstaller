package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type GatewayStore interface {
	ReserveRolloutRestart(context.Context, contracts.HAGateway, contracts.HAGateway, string, string) (contracts.HAApp, error)
	ReserveRolloutDrain(context.Context, contracts.HAGateway, contracts.HAGateway, string, string) (contracts.HAGateway, error)
	BeginHAGateway(context.Context, contracts.HAGateway) error
	UpdateHAGateway(context.Context, contracts.HAGateway, contracts.HAGateway) error
	HAGateway(context.Context, string) (contracts.HAGateway, error)
	HAGateways(context.Context) ([]contracts.HAGateway, error)
}

var (
	ErrGatewayFailed  = errors.New("gateway startup not confirmed")
	ErrGatewayChanged = errors.New("gateway snapshot or routes changed")
	ErrGatewayCleanup = errors.New("gateway shutdown pending")
)

const gatewayTimeout = 5 * time.Minute

// Only the pinned local application supplies the Agent address. In particular,
// a lost startup reply must never redirect cleanup to another healthy seat.
func (s Reservations) gatewayRequest(ctx context.Context, g contracts.HAGateway, action string) (contracts.HAGatewayRequest, error) {
	var q contracts.HAGatewayRequest
	for _, a := range g.Apps {
		if a.Seat != g.Seat {
			continue
		}
		if a.State != "running" || a.PrimaryID != g.PrimaryID || a.ServerID != g.ServerID || a.NodeID != g.NodeID {
			return q, store.ErrHAConflict
		}
		op := "check"
		if action == "stop" {
			op = "stop"
		}
		app, _, err := s.appRequest(ctx, a, op)
		if err != nil {
			return q, err
		}
		if action == "probe" && !app.DCS.Trust.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
			return q, store.ErrHAConflict
		}
		return contracts.HAGatewayRequest{ID: g.ID, PerSeat: g.PerSeat, Action: action, App: app, Apps: g.Apps}, nil
	}
	return q, store.ErrHAConflict
}

func (s Reservations) StartGateway(ctx context.Context, id, seat string) (contracts.HAGateway, bool, error) {
	return s.startGateway(ctx, id, seat, false, nil)
}
func (s Reservations) StartLocalGateway(ctx context.Context, id, seat string) (contracts.HAGateway, bool, error) {
	return s.startGateway(ctx, id, seat, true, nil)
}
func (s Reservations) startGateway(ctx context.Context, id, seat string, local bool, pin *contracts.HAApp) (contracts.HAGateway, bool, error) {
	var zero contracts.HAGateway
	if seat != "A" && seat != "B" && seat != "C" {
		return zero, false, store.ErrHAConflict
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	existing, err := s.Store.HAGateways(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, g := range existing {
		if g.ServerID != id {
			continue
		}
		if g.LocalOnly != local {
			return zero, false, store.ErrHAConflict
		}
		if g.Seat != seat {
			if !g.PerSeat {
				return zero, false, store.ErrHAConflict
			}
			continue
		}
		if pin != nil && !slices.Equal(g.Apps, []contracts.HAApp{*pin}) {
			return zero, false, ErrGatewayChanged
		}
		got, err := s.VerifyGateway(ctx, g.ID)
		return got, false, err
	}
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return zero, false, err
	}
	apps, err := s.Store.HAApps(ctx)
	if err != nil {
		return zero, false, err
	}
	var primary string
	for _, a := range apps {
		if a.ServerID == id && a.Seat == seat && a.State == "running" && a.ManifestSHA256 == server.ManifestSHA256 {
			primary = a.PrimaryID
			break
		}
	}
	if primary == "" {
		return zero, false, store.ErrHAConflict
	}
	scope := ""
	if local {
		scope = seat
	}
	snapshot, err := s.appRoutes(ctx, primary, scope, true)
	if err != nil || pin != nil && !slices.Equal(snapshot, []contracts.HAApp{*pin}) {
		return zero, false, ErrGatewayChanged
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	now := time.Now().UTC()
	g := contracts.HAGateway{LocalOnly: local, PerSeat: true, ID: hex.EncodeToString(nonce[:]), PrimaryID: primary, ServerID: id, Seat: seat, NodeID: server.Members[seat[0]-'A'].NodeID, State: "starting", CreatedAt: now, UpdatedAt: now, Apps: snapshot}
	req, err := s.gatewayRequest(ctx, g, "probe")
	if err != nil {
		return zero, false, err
	}
	if err = s.Agent.ApplyHAGateway(ctx, req); err != nil {
		if errors.Is(err, nodes.ErrHAGatewayUnsupported) {
			return zero, false, err
		}
		return zero, false, ErrGatewayFailed
	}
	if err = s.Store.BeginHAGateway(ctx, g); err != nil {
		return zero, false, err
	}
	req.Action = "start"
	if s.Agent.ApplyHAGateway(ctx, req) == nil && s.checkGateway(ctx, g) == nil {
		next := g
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if s.Store.UpdateHAGateway(ctx, g, next) == nil {
			return next, true, nil
		}
	}
	if s.stopGateway(context.WithoutCancel(ctx), g) != nil {
		return zero, false, ErrGatewayCleanup
	}
	return zero, false, ErrGatewayFailed
}

func (s Reservations) checkGateway(ctx context.Context, g contracts.HAGateway) error {
	before, err := s.currentSwitch(ctx, g.PrimaryID)
	if err != nil || before.State == "switching" {
		return ErrGatewayChanged
	}
	scope := ""
	if g.LocalOnly {
		scope = g.Seat
	}
	apps, err := s.appRoutes(ctx, g.PrimaryID, scope, !g.LocalOnly)
	if err != nil || !slices.Equal(apps, g.Apps) {
		return ErrGatewayChanged
	}
	req, err := s.gatewayRequest(ctx, g, "check")
	if err != nil || s.Agent.ApplyHAGateway(ctx, req) != nil {
		return ErrGatewayChanged
	}
	if after, err := s.currentSwitch(ctx, g.PrimaryID); err != nil || after != before {
		return ErrGatewayChanged
	}
	return nil
}

func (s Reservations) VerifyGateway(ctx context.Context, id string) (contracts.HAGateway, error) {
	var zero contracts.HAGateway
	g, err := s.Store.HAGateway(ctx, id)
	if err != nil {
		return zero, err
	}
	if g.State != "running" {
		return zero, store.ErrHAConflict
	}
	if err = s.checkGateway(ctx, g); err != nil {
		return zero, err
	}
	if current, err := s.Store.HAGateway(ctx, id); err != nil || !reflect.DeepEqual(current, g) {
		return zero, ErrGatewayChanged
	}
	return g, nil
}

func (s Reservations) StopGateway(ctx context.Context, id string) error {
	g, err := s.Store.HAGateway(ctx, id)
	if err != nil {
		return err
	}
	return s.stopGateway(ctx, g)
}

func (s Reservations) stopGateway(ctx context.Context, g contracts.HAGateway) error {
	if g.State == "stopped" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 135*time.Second)
	defer cancel()
	if g.State != "stopping" {
		next := g
		next.State, next.UpdatedAt = "stopping", time.Now().UTC()
		if s.Store.UpdateHAGateway(ctx, g, next) != nil {
			return ErrGatewayCleanup
		}
		g = next
	}
	// Cleanup must remain possible after TLS expiry and without healthy routes.
	req, err := s.gatewayRequest(ctx, g, "stop")
	if err != nil || s.Agent.ApplyHAGateway(ctx, req) != nil {
		return ErrGatewayCleanup
	}
	next := g
	next.State, next.UpdatedAt = "stopped", time.Now().UTC()
	if s.Store.UpdateHAGateway(ctx, g, next) != nil {
		return ErrGatewayCleanup
	}
	return nil
}

func (s Reservations) ReconcileGateways(ctx context.Context, now time.Time) error {
	rows, err := s.Store.HAGateways(ctx)
	if err != nil {
		return err
	}
	for _, g := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if g.State == "stopping" || g.State == "starting" && !now.Before(g.CreatedAt.Add(gatewayTimeout)) {
			if s.stopGateway(ctx, g) != nil {
				err = ErrGatewayCleanup
			}
		}
	}
	return err
}

// DrainRolloutGate verifies a surviving route before committing a resumable
// stop. The upstream traffic director remains under operator control.
func (s Reservations) DrainRolloutGate(ctx context.Context, server, id, name, target string) error {
	g, err := s.Store.HAGateway(ctx, id)
	if err != nil {
		return err
	}
	if g.ServerID != server || !g.LocalOnly || g.State != "running" {
		return store.ErrHAConflict
	}
	rows, err := s.Store.HAGateways(ctx)
	if err != nil {
		return err
	}
	for _, candidate := range rows {
		if candidate.PrimaryID != g.PrimaryID || !candidate.LocalOnly || candidate.Seat == g.Seat || candidate.State != "running" {
			continue
		}
		peer, err := s.VerifyGateway(ctx, candidate.ID)
		if err != nil {
			continue
		}
		next, err := s.Store.ReserveRolloutDrain(ctx, g, peer, name, target)
		if err != nil {
			return err
		}
		return s.stopGateway(ctx, next)
	}
	return store.ErrHAConflict
}

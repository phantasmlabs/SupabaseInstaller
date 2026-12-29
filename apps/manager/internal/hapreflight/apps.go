package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type AppStore interface {
	FunctionStore
	UpdateHAApp(context.Context, contracts.HAApp, contracts.HAApp) error
	HAApp(context.Context, string) (contracts.HAApp, error)
	HAApps(context.Context) ([]contracts.HAApp, error)
}

var (
	ErrAppFailed  = errors.New("app startup not confirmed")
	ErrAppChanged = errors.New("app routing not verified")
	ErrAppCleanup = errors.New("app shutdown pending")
)

const appTimeout = 300 * time.Second

// Reconstruct the local database pin from the immutable deployment and both
// reserved replica runs. For stop, never require a live leader or valid TLS.
func (s Reservations) appRequest(ctx context.Context, w contracts.HAApp, action string) (contracts.HAAppRequest, [2]string, error) {
	var req contracts.HAAppRequest
	var ids [2]string
	if w.Seat != "A" && w.Seat != "B" && w.Seat != "C" || w.Rest < 1 || w.Functions < 1 {
		return req, ids, store.ErrHAConflict
	}
	i := int(w.Seat[0] - 'A')
	p, err := s.Store.HAPrimary(ctx, w.PrimaryID)
	if err != nil || p.State != "running" || p.ID != w.PrimaryID || p.ServerID != w.ServerID ||
		p.DCSID != w.DCSID || p.SeedID != w.SeedID || p.SystemID != w.SystemID || p.ManifestSHA256 != w.ManifestSHA256 || p.WorkspaceID != w.WorkspaceID {
		return req, ids, store.ErrHAConflict
	}
	d, err := s.Store.HADCS(ctx, p.DCSID)
	if err != nil || d.State != "running" || d.ID != p.DCSID || d.ServerID != p.ServerID ||
		d.WorkspaceID != p.WorkspaceID || d.ManifestSHA256 != p.ManifestSHA256 {
		return req, ids, store.ErrHAConflict
	}
	x, err := s.dcsInputs(ctx, d)
	if err != nil {
		return req, ids, err
	}
	m := x.server.Members[i]
	if x.server.State != "prepared" || m.Seat != w.Seat || m.NodeID != w.NodeID || m.Replicas["postgrest"] < w.Rest || m.Replicas["functions"] < w.Functions {
		return req, ids, store.ErrHAConflict
	}
	ids, err = s.replicaRuns(ctx, p, x.server)
	if err != nil {
		return req, ids, err
	}
	req = contracts.HAAppRequest{ID: w.ID, PrimaryID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID, Action: action,
		DCS: contracts.HADCSRequest{ID: d.ID, Action: "check",
			Workspace: workspaceRequest(x.server, x.allocation, x.workspace, i, "check"),
			Trust:     trustRequest(x.trust, x.server, i, "check"),
		},
	}
	if w.AuthAPI != "" && w.AuthAPI != "https://"+strings.ToLower(strings.TrimSuffix(x.allocation.Plan.Ingress.HTTPHost, ".")) {
		return req, ids, store.ErrHAConflict
	}
	req.Rest, req.Functions = w.Rest, w.Functions
	if !w.MatchesServices(m.Replicas) {
		return req, ids, store.ErrHAConflict
	}
	req.AuthEgress = w.AuthEgress
	req.AuthManualLinking = w.AuthManualLinking
	req.AuthAPI, req.AuthSite = w.AuthAPI, w.AuthSite
	req.Auth, req.Storage, req.Supavisor, req.StorageBackendSHA256 = w.Auth, w.Storage, w.Supavisor, w.StorageBackendSHA256
	if action == "probe" {
		req.Releases, err = s.activeReleases(ctx, w.ServerID)
	} else {
		req.Releases, err = s.Store.HAAppReleases(ctx, w.ID)
	}
	if err != nil {
		return req, ids, err
	}
	req.RequireJWT = w.RequireJWT
	if action == "probe" {
		req.RequireJWT = len(req.Releases) > 0
	}
	for _, svc := range x.allocation.Plan.Services {
		switch {
		case svc.Name == "auth" && w.Auth > 0:
			req.AuthPool = svc.Pool
		case svc.Name == "storage" && w.Storage > 0:
			req.StoragePool = svc.Pool
		case svc.Name == "supavisor" && w.Supavisor > 0:
			req.SupavisorPool = svc.Pool
			req.PoolerClients, req.PoolerInternal = x.allocation.Plan.Budget.PoolerClients, x.allocation.Plan.Budget.PoolerInternal
		}
		if svc.Name == "postgrest" {
			req.Pool = svc.Pool
		}
	}
	for j, member := range x.server.Members {
		if member.Ports["writer"] > 0 {
			req.Hosts = append(req.Hosts, "writer-"+string(rune('a'+j)))
		}
	}
	if i != 0 {
		req.StandbyID = ids[i-1]
	}
	if action == "stop" {
		req.DCS.Action = "stop"
		return req, ids, nil
	}
	if action == "probe" && !x.trust.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
		return req, ids, store.ErrHAConflict
	}
	return req, ids, nil
}

func (s Reservations) StartApp(ctx context.Context, id, seat string) (contracts.HAApp, bool, error) {
	return s.startPinnedApp(ctx, id, seat, nil, "")
}

func (s Reservations) startPinnedApp(ctx context.Context, id, seat string, pin *[]contracts.HAFunctionRelease, primary string) (contracts.HAApp, bool, error) {
	return s.startSizedApp(ctx, id, seat, pin, primary, 0, 0)
}

func (s Reservations) StartSizedApp(ctx context.Context, id, seat string, rest, functions int) (contracts.HAApp, bool, error) {
	if rest < 1 || functions < 1 || rest > 100 || functions > 100 {
		return contracts.HAApp{}, false, ErrInvalid
	}
	return s.startSizedApp(ctx, id, seat, nil, "", rest, functions)
}

func (s Reservations) startSizedApp(ctx context.Context, id, seat string, pin *[]contracts.HAFunctionRelease, primary string, rest, functions int) (contracts.HAApp, bool, error) {
	var zero contracts.HAApp
	if seat != "A" && seat != "B" && seat != "C" {
		return zero, false, store.ErrHAConflict
	}
	rows, err := s.Store.HAApps(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, w := range rows {
		if w.ServerID == id && w.Seat == seat {
			if rest > 0 && (rest != w.Rest || functions != w.Functions) {
				return zero, false, store.ErrHAConflict
			}
			if primary != "" && primary != w.PrimaryID {
				return zero, false, ErrAppChanged
			}
			if pin != nil {
				actual, e := s.Store.HAAppReleases(ctx, w.ID)
				if e != nil || !sameReleases(*pin, actual) {
					return zero, false, ErrAppChanged
				}
			}
			got, err := s.VerifyApp(ctx, w.ID)
			return got, false, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, appTimeout)
	defer cancel()
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return zero, false, err
	}
	primaries, err := s.Store.HAPrimaries(ctx)
	if err != nil {
		return zero, false, err
	}
	var p contracts.HAPrimary
	for _, r := range primaries {
		if r.ServerID == id {
			p = r
			break
		}
	}
	if primary != "" && primary != p.ID || p.State != "running" || p.ManifestSHA256 != server.ManifestSHA256 {
		return zero, false, store.ErrHAConflict
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	now := time.Now().UTC()
	m := server.Members[seat[0]-'A']
	w := contracts.HAApp{ID: hex.EncodeToString(nonce[:]), ServerID: id, PrimaryID: p.ID, SeedID: p.SeedID,
		DCSID: p.DCSID, WorkspaceID: p.WorkspaceID, ManifestSHA256: p.ManifestSHA256, SystemID: p.SystemID,
		Seat: seat, NodeID: m.NodeID, Rest: m.Replicas["postgrest"], Functions: m.Replicas["functions"], State: "starting", CreatedAt: now, UpdatedAt: now}
	if rest > 0 {
		if rest > w.Rest || functions > w.Functions {
			return zero, false, store.ErrHAConflict
		}
		w.Rest, w.Functions = rest, functions
	}
	if err := selectAppServices(&w, m.Replicas); err != nil {
		return zero, false, err
	}
	req, ids, err := s.appRequest(ctx, w, "probe")
	if err != nil {
		return zero, false, err
	}
	// BeginHAAppWithFunctions rechecks these exact digests in its write transaction.
	if pin != nil && !sameReleases(req.Releases, *pin) {
		return zero, false, ErrAppChanged
	}
	w.RequireJWT = req.RequireJWT
	routes, err := s.WriterRoutes(ctx, p.ID)
	if err != nil || !slices.Equal(req.Hosts, routes.Hosts) {
		return zero, false, store.ErrHAConflict
	}
	if err = s.Agent.ApplyHAApp(ctx, req); err != nil {
		if errors.Is(err, nodes.ErrHAAppUnsupported) {
			return zero, false, err
		}
		return zero, false, ErrAppFailed
	}
	envelope, err := s.Store.HAServerEnvelope(ctx, server)
	if err != nil {
		return zero, false, err
	}
	keys, err := s.Cipher.OpenHAServerEnvelope(server, envelope)
	if err != nil {
		return zero, false, err
	}
	req.Action, req.Password, req.JWTSecret = "start", keys.DatabasePassword, keys.JWTSecret
	started, err := s.launchApp(ctx, w, ids, routes.IDs, req)
	if err != nil {
		return zero, false, err
	}
	if started && s.checkApp(ctx, w) == nil {
		next := w
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if s.Store.UpdateHAApp(ctx, w, next) == nil {
			return next, true, nil
		}
	}
	if s.stopApp(context.WithoutCancel(ctx), w) != nil {
		return zero, false, ErrAppCleanup
	}
	return zero, false, ErrAppFailed
}

// Compare the same switch record on both sides of the Agent observation.
// Recheck every planned proxy even when the application itself is healthy.
func (s Reservations) checkApp(ctx context.Context, w contracts.HAApp) error {
	before, err := s.currentSwitch(ctx, w.PrimaryID)
	if err != nil || before.State == "switching" {
		return ErrAppChanged
	}
	req, _, err := s.appRequest(ctx, w, "check")
	if err != nil {
		return ErrAppChanged
	}
	routes, err := s.WriterRoutes(ctx, w.PrimaryID)
	if err != nil || !slices.Equal(req.Hosts, routes.Hosts) || s.Agent.ApplyHAApp(ctx, req) != nil {
		return ErrAppChanged
	}
	if after, err := s.currentSwitch(ctx, w.PrimaryID); err != nil || after != before {
		return ErrAppChanged
	}
	return nil
}

func (s Reservations) VerifyApp(ctx context.Context, id string) (contracts.HAApp, error) {
	var zero contracts.HAApp
	w, err := s.Store.HAApp(ctx, id)
	if err != nil {
		return zero, err
	}
	if w.State != "running" {
		return zero, store.ErrHAConflict
	}
	if err = s.checkApp(ctx, w); err != nil {
		return zero, err
	}
	if current, err := s.Store.HAApp(ctx, id); err != nil || current != w {
		return zero, ErrAppChanged
	}
	return w, nil
}

func (s Reservations) StopApp(ctx context.Context, id string) error {
	b, err := s.Store.HAApp(ctx, id)
	if err != nil {
		return err
	}
	return s.stopApp(ctx, b)
}

func (s Reservations) stopApp(ctx context.Context, b contracts.HAApp) error {
	if b.State == "stopped" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 135*time.Second)
	defer cancel()
	if b.State != "stopping" {
		next := b
		next.State, next.UpdatedAt = "stopping", time.Now().UTC()
		if err := s.Store.UpdateHAApp(ctx, b, next); err != nil {
			if b.State == "running" && errors.Is(err, store.ErrHAConflict) {
				return store.ErrHAConflict
			}
			return ErrAppCleanup
		}
		b = next
	}
	req, _, err := s.appRequest(ctx, b, "stop")
	if err != nil || s.Agent.ApplyHAApp(ctx, req) != nil {
		return ErrAppCleanup
	}
	next := b
	next.State, next.UpdatedAt = "stopped", time.Now().UTC()
	if s.Store.UpdateHAApp(ctx, b, next) != nil {
		return ErrAppCleanup
	}
	return nil
}

func (s Reservations) ReconcileApps(ctx context.Context, now time.Time) error {
	rows, err := s.Store.HAApps(ctx)
	if err != nil {
		return err
	}
	for _, b := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if b.State == "stopping" || b.State == "starting" && !now.Before(b.CreatedAt.Add(appTimeout)) {
			if s.stopApp(ctx, b) != nil {
				err = ErrAppCleanup
			}
		}
	}
	return err
}

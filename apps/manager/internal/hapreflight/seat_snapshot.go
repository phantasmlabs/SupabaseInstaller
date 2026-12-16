package hapreflight

import (
	"context"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

// StoppedSeatPlan is a read-only projection. Never persist a purge intent
// when an operator is only making an offline copy before retirement.
func (s Reservations) StoppedSeatPlan(ctx context.Context, j store.HAShutdown, seat string) (contracts.HAPurgeRequest, error) {
	var empty contracts.HAPurgeRequest
	if seat != "A" && seat != "B" && seat != "C" {
		return empty, store.ErrHAConflict
	}
	p, e := s.Store.HAPurgePlan(ctx, j)
	if e != nil || p.Receipts != -1 || p.HAShutdown != j {
		return empty, store.ErrHAConflict
	}
	w, e := s.Store.HAWorkspace(ctx, p.Workspace)
	if e != nil || w.ID != p.Workspace || w.ServerID != j.Server || w.State != "ready" {
		return empty, store.ErrHAConflict
	}
	server, e := s.Store.HAServer(ctx, j.Server)
	if e != nil || server.ID != j.Server || server.ManifestSHA256 != w.ManifestSHA256 {
		return empty, store.ErrHAConflict
	}
	a, e := s.Store.HAAllocation(ctx, j.Server)
	if e != nil || a.State != "allocated" || a.ConfigSHA256 != server.ConfigSHA256 {
		return empty, store.ErrHAConflict
	}
	q := contracts.HAPurgeRequest{Action: "probe", RunID: j.Run, HoldID: j.Hold, SeedID: p.Seed, SystemID: p.System, Workspace: workspaceRequest(server, a, w, int(seat[0]-'A'), "check")}
	if !q.Valid() || q.Workspace.Seat != seat {
		return empty, store.ErrHAConflict
	}
	return q, nil
}

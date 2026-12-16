package hapreflight

import (
	"context"
	"errors"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

var ErrPurgePending = errors.New("HA data deletion awaiting receipts")

type purgeAgent interface {
	ApplyHAPurge(context.Context, contracts.HAPurgeRequest) error
}

func (s Reservations) PurgeData(ctx context.Context, j store.HAShutdown) error {
	p, err := s.Store.HAPurgePlan(ctx, j)
	if err != nil {
		return err
	}
	return s.executePurge(ctx, p)
}
func (s Reservations) executePurge(ctx context.Context, p store.HAPurge) error {
	// The reconciler may resume only an existing authorization. Never call
	// BeginHAPurge for a plan reconstructed from a maintenance hold alone.
	failure := ErrPurgePending
	if p.Receipts < 0 {
		failure = store.ErrHAConflict
	}
	agent, ok := s.Agent.(purgeAgent)
	if !ok {
		return failure
	}
	w, err := s.Store.HAWorkspace(ctx, p.Workspace)
	if err != nil || w.ServerID != p.Server {
		return failure
	}
	if p.Receipts != 7 {
		server, e := s.Store.HAServer(ctx, p.Server)
		if e != nil || server.ID != p.Server || server.ManifestSHA256 != w.ManifestSHA256 || w.State != "ready" {
			return failure
		}
		a, e := s.Store.HAAllocation(ctx, p.Server)
		if e != nil || a.State != "allocated" || a.ConfigSHA256 != server.ConfigSHA256 {
			return failure
		}
		var requests [3]contracts.HAPurgeRequest
		for i := range requests {
			r := contracts.HAPurgeRequest{Workspace: workspaceRequest(server, a, w, i, "check"), RunID: p.Run, HoldID: p.Hold, SeedID: p.Seed, SystemID: p.System, Action: "probe"}
			if !r.Valid() || r.Workspace.Seat != string(rune('A'+i)) {
				return failure
			}
			requests[i] = r
		}
		if p.Receipts < 0 {
			var probes sync.WaitGroup
			var ready [3]bool
			for i, r := range requests {
				probes.Go(func() { ready[i] = agent.ApplyHAPurge(ctx, r) == nil })
			}
			probes.Wait()
			if ready != [3]bool{true, true, true} || ctx.Err() != nil {
				return store.ErrHAConflict
			}
			if e := s.Store.BeginHAPurge(ctx, p); e != nil {
				return e
			}
			p.Receipts = 0
		}
		var wg sync.WaitGroup
		var confirmed [3]bool
		for i, r := range requests {
			if p.Receipts&(1<<i) != 0 {
				confirmed[i] = true
				continue
			}
			wg.Go(func() {
				r.Action = "purge"
				confirmed[i] = agent.ApplyHAPurge(ctx, r) == nil && s.Store.AckHAPurge(ctx, p, i) == nil
			})
		}
		wg.Wait()
		if confirmed != [3]bool{true, true, true} {
			return ErrPurgePending
		}
	}
	// After all three acknowledgements the original empty-workspace check
	// cannot pass on a node that intentionally retains a purge tombstone.
	if w.State == "ready" {
		next := w
		next.State = "removing"
		next.UpdatedAt = time.Now().UTC()
		if s.Store.UpdateHAWorkspace(ctx, w, next) != nil {
			return ErrPurgePending
		}
		w = next
	}
	if s.removeWorkspace(ctx, w) != nil {
		return ErrPurgePending
	}
	return nil
}
func (s Reservations) ReconcilePurges(ctx context.Context) error {
	jobs, err := s.Store.PendingHAPurges(ctx)
	if err != nil {
		return err
	}
	var result error
	for _, j := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p, e := s.Store.HAPurgePlan(ctx, j)
		if e != nil || p.Receipts < 0 || s.executePurge(ctx, p) != nil {
			result = ErrPurgePending
		}
	}
	return result
}

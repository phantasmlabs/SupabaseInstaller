package hapreflight

import (
	"context"
	"errors"

	"supabase-manager/apps/manager/internal/store"
)

var ErrShutdownPending = errors.New("HA group shutdown awaits acknowledgement")

func (s Reservations) RevokeTrustPair(ctx context.Context, j store.HAShutdown, current, next string) error {
	db, ok := s.Store.(interface {
		RequestHATrustRevocation(context.Context, store.HAShutdown, string, string) error
	})
	if !ok {
		return store.ErrHAConflict
	}
	if err := db.RequestHATrustRevocation(ctx, j, current, next); err != nil {
		return err
	}
	return s.resumeShutdown(ctx, j)
}

func (s Reservations) CleanupRuntime(ctx context.Context, j store.HAShutdown) error {
	if err := s.Store.RequestHARuntimeCleanup(ctx, j); err != nil {
		return err
	}
	return s.resumeShutdown(ctx, j)
}

func (s Reservations) Shutdown(ctx context.Context, j store.HAShutdown) error {
	if err := s.Store.RequestHAShutdown(ctx, j); err != nil {
		return err
	}
	return s.resumeShutdown(ctx, j)
}

func (s Reservations) resumeShutdown(ctx context.Context, j store.HAShutdown) error {
	stops := map[string]func(context.Context, string) error{
		"candidate": func(ctx context.Context, id string) error {
			db, ok := s.Store.(rotationStore)
			if !ok {
				return store.ErrHAConflict
			}
			pair, err := db.HATrustRotation(ctx, id)
			if err != nil || pair.Next.ID != id || pair.Next.ServerID != j.Server {
				return store.ErrHAConflict
			}
			return s.removeCandidate(ctx, db, pair)
		},
		"trust": s.RemoveTrust, "gateway": s.StopGateway, "app": s.StopApp, "writer": s.StopWriter, "standby": s.StopStandby, "primary": s.StopPrimary, "dcs": s.StopDCS,
	}
	// Each successful call must advance the durable journal. Stop on an
	// ambiguous receipt, never skip a dependency or loop on stale inventory.
	var lastKind, lastID string
	for ctx.Err() == nil {
		kind, id, err := s.Store.NextHAShutdown(ctx, j)
		if err != nil || id == "" || kind == lastKind && id == lastID {
			return ErrShutdownPending
		}
		if kind == "done" && id == j.Run {
			return nil
		}
		stop := stops[kind]
		if stop == nil || (kind == "dcs" && id != j.Run) || stop(ctx, id) != nil {
			return ErrShutdownPending
		}
		lastKind, lastID = kind, id
	}
	return ErrShutdownPending
}

func (s Reservations) ReconcileShutdowns(ctx context.Context) error {
	jobs, err := s.Store.PendingHAShutdowns(ctx)
	if err != nil {
		return err
	}
	var result error
	for _, j := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.resumeShutdown(ctx, j) != nil {
			result = ErrShutdownPending
		}
	}
	return result
}

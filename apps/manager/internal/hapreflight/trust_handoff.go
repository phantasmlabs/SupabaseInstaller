package hapreflight

import (
	"context"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type handoffStore interface {
	HATrustHandoff(context.Context, store.HAShutdown, string, string) (bool, error)
	BeginHATrustHandoff(context.Context, store.HAShutdown, contracts.HATrustRotation, contracts.HAServer, contracts.HAPreflightReport) error
}

// SwitchStoppedTrust requires an independently approved and completed shutdown.
// Replaying this exact request after a lost response cannot rotate a second time.
func (s Reservations) SwitchStoppedTrust(ctx context.Context, j store.HAShutdown, current, next string) error {
	db, ok := s.Store.(handoffStore)
	if !ok {
		return store.ErrHAConflict
	}
	pending, err := db.HATrustHandoff(ctx, j, current, next)
	if err != nil {
		return err
	}
	if !pending {
		d, err := s.Store.HADCS(ctx, j.Run)
		if err != nil || d.State != "stopped" || d.ServerID != j.Server || d.TrustID != current {
			return store.ErrHAConflict
		}
		pair, err := s.verifyHandoffPair(ctx, current, next, false)
		if err != nil {
			return err
		}
		if pair.Next.ID != next || pair.Next.ServerID != j.Server {
			return store.ErrHAConflict
		}
		server, _, report, err := s.observeServer(ctx, j.Server)
		if err != nil {
			return err
		}
		if err = db.BeginHATrustHandoff(ctx, j, pair, server, report); err != nil {
			return err
		}
	}
	if err = s.resumeShutdown(ctx, j); err != nil {
		return err
	}
	installed, err := s.VerifyTrust(ctx, next)
	if err != nil || installed.ServerID != j.Server || !installed.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
		return ErrTrustChanged
	}
	return nil
}

type jointStore interface {
	rotationStore
	postgresProgress
	BeginJointTrustHandoff(context.Context, contracts.HATrustRotation) error
	JointTrustHandoff(context.Context, string, string) (bool, error)
}

// A terminal joint receipt proves all nine authorized live steps. At this
// point only the new chain must be valid; the old chain may have expired.
func (s Reservations) verifyHandoffPair(ctx context.Context, current, next string, jointRequired bool) (contracts.HATrustRotation, error) {
	var empty contracts.HATrustRotation
	db, ok := s.Store.(jointStore)
	if !ok {
		return empty, store.ErrHAConflict
	}
	p, err := db.PostgresCheckpoint(ctx, next)
	if err != nil {
		return empty, err
	}
	if !p.Joint || p.Verified != 9 || p.Pending != 0 {
		if jointRequired {
			return empty, store.ErrHAConflict
		}
		return s.VerifyTrustRotation(ctx, current)
	}
	pair, err := db.HATrustRotation(ctx, next)
	if err != nil {
		return empty, err
	}
	if pair.CurrentID != current || pair.Next.ID != next || pair.Digests == [3]string{} || s.checkHandoffFiles(ctx, pair.Next) != nil {
		return empty, ErrTrustChanged
	}
	return pair, nil
}

func (s Reservations) checkHandoffFiles(ctx context.Context, op contracts.HATrust) error {
	server, err := s.Store.HAServer(ctx, op.ServerID)
	if err != nil || server.State != "prepared" || server.ManifestSHA256 != op.ManifestSHA256 || op.State != "installed" || !op.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
		return ErrTrustChanged
	}
	for i := range op.Members {
		if s.Agent.ApplyHATrust(ctx, trustRequest(op, server, i, "check")) != nil {
			return ErrTrustChanged
		}
	}
	return ctx.Err()
}

func (s Reservations) CompleteJointTrust(ctx context.Context, current, next string) error {
	db, ok := s.Store.(jointStore)
	if !ok {
		return store.ErrHAConflict
	}
	started, err := db.JointTrustHandoff(ctx, current, next)
	if err != nil {
		return err
	}
	if !started {
		pair, err := s.verifyHandoffPair(ctx, current, next, true)
		if err != nil {
			return err
		}
		if err = db.BeginJointTrustHandoff(ctx, pair); err != nil {
			return err
		}
	}
	if err = s.RemoveTrust(ctx, current); err != nil {
		return ErrTrustCleanup
	}
	installed, err := s.Store.HATrust(ctx, next)
	if err != nil {
		return err
	}
	return s.checkHandoffFiles(ctx, installed)
}

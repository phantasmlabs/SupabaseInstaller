package hapreflight

import (
	"context"
	"errors"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type rotationStore interface {
	HATrustRotations(context.Context) ([]contracts.HATrustRotation, error)
	HATrustRotation(context.Context, string) (contracts.HATrustRotation, error)
	BeginHATrustRotation(context.Context, contracts.HATrustRotation) error
	UpdateHATrustRotation(context.Context, contracts.HATrustRotation, contracts.HATrustRotation) error
}

func (s Reservations) TrustRotations(ctx context.Context) ([]contracts.HATrustRotation, error) {
	db, ok := s.Store.(rotationStore)
	if !ok {
		return nil, nodes.ErrHATrustRotationUnsupported
	}
	return db.HATrustRotations(ctx)
}

// A lost response reuses the same installed cohort. Keys from an interrupted
// installation are intentionally unrecoverable; reconcile removes all copies.
func (s Reservations) PrepareTrustRotation(ctx context.Context, currentID string) (contracts.HATrustRotation, bool, error) {
	var none contracts.HATrustRotation
	db, ok := s.Store.(rotationStore)
	if _, supported := s.Agent.(rotationAgent); !ok || !supported {
		return none, false, nodes.ErrHATrustRotationUnsupported
	}
	rows, err := db.HATrustRotations(ctx)
	if err != nil {
		return none, false, err
	}
	for _, r := range rows {
		if r.CurrentID == currentID {
			checked, err := s.confirmRotation(ctx, db, r, true)
			return checked, false, err
		}
	}
	cur, err := s.Store.HATrust(ctx, currentID)
	if err != nil {
		return none, false, err
	}
	if cur.State != "installed" || !cur.ExpiresAt.After(time.Now()) {
		return none, false, store.ErrHAConflict
	}
	server, err := s.Store.HAServer(ctx, cur.ServerID)
	if err != nil {
		return none, false, err
	}
	if server.State != "prepared" || server.ManifestSHA256 != cur.ManifestSHA256 {
		return none, false, ErrTrustChanged
	}
	if s.Checks != nil {
		select {
		case s.Checks.slots <- struct{}{}:
			defer func() { <-s.Checks.slots }()
		default:
			return none, false, ErrBusy
		}
	}
	ctx, cancel := context.WithTimeout(ctx, trustTimeout)
	defer cancel()
	next, files, wipe, err := issueTrust(server, time.Now().UTC())
	if err != nil {
		return none, false, ErrTrustFailed
	}
	wipe = sync.OnceFunc(wipe)
	defer wipe()
	if !next.ExpiresAt.After(cur.ExpiresAt) {
		return none, false, store.ErrHAConflict
	}
	for i := range cur.Members {
		if s.Agent.ApplyHATrust(ctx, trustRequest(cur, server, i, "check")) != nil {
			return none, false, ErrTrustChanged
		}
		probe := trustRequest(next, server, i, "probe")
		probe.RequirePostgres = true
		if err := s.Agent.ApplyHATrust(ctx, probe); err != nil {
			return none, false, ErrTrustFailed
		}
	}
	r := contracts.HATrustRotation{CurrentID: currentID, Next: next}
	if err := db.BeginHATrustRotation(ctx, r); err != nil {
		return none, false, err
	}
	if err := s.deliverCandidate(ctx, db, server, r, files); err != nil {
		if s.RemoveTrustRotation(context.WithoutCancel(ctx), currentID, next.ID) != nil {
			return none, false, ErrTrustCleanup
		}
		return none, false, ErrTrustFailed
	}
	wipe()
	installed, err := db.HATrustRotation(ctx, next.ID)
	if err != nil {
		return none, false, err
	}
	checked, err := s.confirmRotation(ctx, db, installed, true)
	return checked, err == nil, err
}

func (s Reservations) deliverCandidate(ctx context.Context, db rotationStore, server contracts.HAServer, r contracts.HATrustRotation, files [3]map[string][]byte) error {
	for i := range files {
		req := trustRequest(r.Next, server, i, "install")
		req.Files = files[i]
		if s.Agent.ApplyHATrust(ctx, req) != nil || s.Agent.ApplyHATrust(ctx, trustRequest(r.Next, server, i, "check")) != nil {
			return ErrTrustFailed
		}
		next := r
		next.Next.Members[i].State = "verified"
		next.Next.UpdatedAt = time.Now().UTC()
		if i == len(files)-1 {
			next.Next.State = "installed"
		}
		if err := db.UpdateHATrustRotation(ctx, r, next); err != nil {
			return err
		}
		r = next
	}
	return nil
}

func (s Reservations) VerifyTrustRotation(ctx context.Context, currentID string) (contracts.HATrustRotation, error) {
	var none contracts.HATrustRotation
	db, ok := s.Store.(rotationStore)
	if !ok {
		return none, nodes.ErrHATrustRotationUnsupported
	}
	rows, err := db.HATrustRotations(ctx)
	if err != nil {
		return none, err
	}
	for _, r := range rows {
		if r.CurrentID == currentID {
			return s.confirmRotation(ctx, db, r, false)
		}
	}
	return none, store.ErrNotFound
}

func (s Reservations) confirmRotation(ctx context.Context, db rotationStore, r contracts.HATrustRotation, stage bool) (contracts.HATrustRotation, error) {
	var none contracts.HATrustRotation
	if r.Next.State != "installed" {
		return none, store.ErrHAConflict
	}
	cur, err := s.Store.HATrust(ctx, r.CurrentID)
	if err != nil {
		return none, err
	}
	server, err := s.Store.HAServer(ctx, cur.ServerID)
	if err != nil {
		return none, err
	}
	if r.Digests == [3]string{} {
		if !stage {
			return none, ErrTrustChanged
		}
		pins, err := s.PrepareOverlap(ctx, server, cur, r.Next)
		if err != nil {
			return none, err
		}
		next := r
		next.Digests = pins.Digests
		if err := db.UpdateHATrustRotation(ctx, r, next); err != nil {
			return none, err
		}
		r = next
	} else {
		pins := TrustOverlap{ServerID: cur.ServerID, CurrentID: cur.ID, NextID: r.Next.ID, Digests: r.Digests}
		if err := s.VerifyOverlap(ctx, server, cur, r.Next, pins); err != nil {
			return none, err
		}
	}
	saved, err := db.HATrustRotation(ctx, r.Next.ID)
	if err != nil || saved != r || !cur.ExpiresAt.After(time.Now()) {
		return none, ErrTrustChanged
	}
	return saved, nil
}

func (s Reservations) RemoveTrustRotation(ctx context.Context, currentID, nextID string) error {
	db, ok := s.Store.(rotationStore)
	if !ok {
		return nodes.ErrHATrustRotationUnsupported
	}
	r, err := db.HATrustRotation(ctx, nextID)
	if err != nil {
		return err
	}
	if currentID != r.CurrentID {
		return store.ErrHAConflict
	}
	if r.Next.State == "removed" {
		if active, e := s.Store.HATrust(ctx, nextID); e == nil && active.State != "removed" {
			return store.ErrHAConflict
		} else if e != nil && !errors.Is(e, store.ErrNotFound) {
			return e
		}
	}
	return s.removeCandidate(ctx, db, r)
}

func (s Reservations) removeCandidate(ctx context.Context, db rotationStore, r contracts.HATrustRotation) error {
	if r.Next.State == "removed" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	server, err := s.Store.HAServer(ctx, r.Next.ServerID)
	if err != nil || server.ManifestSHA256 != r.Next.ManifestSHA256 {
		return ErrTrustCleanup
	}
	if r.Next.State != "removing" {
		next := r
		next.Next.State = "removing"
		next.Next.UpdatedAt = time.Now().UTC()
		if db.UpdateHATrustRotation(ctx, r, next) != nil {
			return ErrTrustCleanup
		}
		r = next
	}
	next := r
	var group sync.WaitGroup
	for i, m := range r.Next.Members {
		if m.State != "removed" {
			group.Go(func() {
				if s.Agent.ApplyHATrust(ctx, trustRequest(r.Next, server, i, "remove")) == nil {
					next.Next.Members[i].State = "removed"
				}
			})
		}
	}
	group.Wait()
	next.Next.State = "removed"
	for _, m := range next.Next.Members {
		if m.State != "removed" {
			next.Next.State = "removing"
		}
	}
	if next != r {
		next.Next.UpdatedAt = time.Now().UTC()
		if db.UpdateHATrustRotation(ctx, r, next) != nil {
			return ErrTrustCleanup
		}
	}
	if next.Next.State != "removed" {
		return ErrTrustCleanup
	}
	return nil
}

func (s Reservations) reconcileRotations(ctx context.Context, now time.Time) error {
	db, ok := s.Store.(rotationStore)
	if !ok {
		return nil
	}
	rows, err := db.HATrustRotations(ctx)
	if err != nil {
		return err
	}
	var result error
	for _, r := range rows {
		cur, err := s.Store.HATrust(ctx, r.CurrentID)
		if err != nil {
			return errors.Join(result, err)
		}
		if progress, ok := s.Store.(postgresProgress); ok && r.Next.State == "installed" && !cur.ExpiresAt.After(now) {
			p, e := progress.PostgresCheckpoint(ctx, r.Next.ID)
			if e != nil {
				return e
			}
			if p.Pending != 0 || p.Verified != 0 {
				continue
			}
		}
		if r.Next.State == "removing" || r.Next.State == "installing" && !now.Before(r.Next.CreatedAt.Add(trustTimeout)) || !cur.ExpiresAt.After(now) {
			if err := s.removeCandidate(ctx, db, r); err != nil {
				result = ErrTrustCleanup
			}
		}
	}
	return result
}

// Never switch a live endpoint based on the clock. Only prepare and verify
// the overlapping generation ahead of an operator-approved change.
func (s Reservations) prepareDueTrust(ctx context.Context, now time.Time) error {
	db, ok := s.Store.(interface {
		DueHATrustCandidates(context.Context, time.Time) ([]string, error)
	})
	if !ok {
		return store.ErrHAConflict
	}
	ids, err := db.DueHATrustCandidates(ctx, now)
	if err != nil {
		return err
	}
	var result error
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, _, err := s.PrepareTrustRotation(ctx, id); err != nil {
			result = ErrTrustFailed
		}
	}
	return result
}

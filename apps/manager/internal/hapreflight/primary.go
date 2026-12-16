package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type PrimaryStore interface {
	BeginHAPrimary(context.Context, contracts.HAPrimary) error
	UpdateHAPrimary(context.Context, contracts.HAPrimary, contracts.HAPrimary) error
	HAPrimary(context.Context, string) (contracts.HAPrimary, error)
	HAPrimaries(context.Context) ([]contracts.HAPrimary, error)
}

var (
	ErrPrimaryFailed  = errors.New("Patroni startup failed")
	ErrPrimaryChanged = errors.New("Patroni leadership not verified")
	ErrPrimaryCleanup = errors.New("Patroni shutdown pending")
)

const primaryTimeout = 150 * time.Second

func primaryRequest(p contracts.HAPrimary, d contracts.HADCSRequest, action string) contracts.HAPrimaryRequest {
	return contracts.HAPrimaryRequest{ID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID, Action: action, DCS: d}
}

func (s Reservations) StartPrimary(ctx context.Context, id string) (contracts.HAPrimary, bool, error) {
	var zero contracts.HAPrimary
	rows, err := s.Store.HAPrimaries(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, p := range rows {
		if p.ServerID == id {
			checked, err := s.VerifyPrimary(ctx, p.ID)
			return checked, false, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, primaryTimeout)
	defer cancel()
	seed, err := s.Store.HASeed(ctx, id)
	if err != nil {
		return zero, false, err
	}
	d, err := s.seedTarget(ctx, id)
	if errors.Is(err, ErrSeedChanged) {
		return zero, false, ErrPrimaryChanged
	}
	if err != nil {
		return zero, false, err
	}
	now := time.Now().UTC()
	if seed.State != "initialized" || !seedMatches(seed, d) || !d.Trust.ExpiresAt.After(now.Add(10*time.Minute)) {
		return zero, false, store.ErrHAConflict
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	p := contracts.HAPrimary{ID: hex.EncodeToString(nonce[:]), ServerID: id, SeedID: seed.ID, SystemID: seed.SystemID, DCSID: d.ID, WorkspaceID: seed.WorkspaceID, ManifestSHA256: seed.ManifestSHA256, State: "starting", CreatedAt: now, UpdatedAt: now}
	if err = s.Agent.ApplyHAPrimary(ctx, primaryRequest(p, d, "probe")); err != nil {
		if errors.Is(err, nodes.ErrHAPrimaryUnsupported) {
			return zero, false, err
		}
		return zero, false, ErrPrimaryFailed
	}
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return zero, false, err
	}
	if server.State != "prepared" || server.ManifestSHA256 != p.ManifestSHA256 {
		return zero, false, store.ErrHAConflict
	}
	envelope, err := s.Store.HAServerEnvelope(ctx, server)
	if err != nil {
		return zero, false, err
	}
	keys, err := s.Cipher.OpenHAServerEnvelope(server, envelope)
	if err != nil {
		return zero, false, err
	}
	if err = s.Store.BeginHAPrimary(ctx, p); err != nil {
		return zero, false, err
	}
	start := primaryRequest(p, d, "start")
	start.Password = keys.DatabasePassword
	if s.Agent.ApplyHAPrimary(ctx, start) == nil && s.Agent.ApplyHAPrimary(ctx, primaryRequest(p, d, "check")) == nil {
		next := p
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if s.Store.UpdateHAPrimary(ctx, p, next) == nil {
			return next, true, nil
		}
	}
	// A lost acknowledgement can hide a live leader. Cancel this exact attempt,
	// never a different start or a concurrently committed running operation.
	if s.stopPrimary(context.WithoutCancel(ctx), p) != nil {
		return zero, false, ErrPrimaryCleanup
	}
	return zero, false, ErrPrimaryFailed
}

func (s Reservations) VerifyPrimary(ctx context.Context, id string) (contracts.HAPrimary, error) {
	var zero contracts.HAPrimary
	p, err := s.Store.HAPrimary(ctx, id)
	if err != nil {
		return zero, err
	}
	if p.State != "running" {
		return zero, store.ErrHAConflict
	}
	if h, err := s.currentSwitch(ctx, id); err != nil {
		return zero, err
	} else if h.ID != "" {
		return zero, store.ErrHAConflict
	}
	d, err := s.seedTarget(ctx, p.ServerID)
	if err != nil || d.ID != p.DCSID || d.Workspace.ID != p.WorkspaceID || d.Workspace.ManifestSHA256 != p.ManifestSHA256 {
		return zero, ErrPrimaryChanged
	}
	if s.Agent.ApplyHAPrimary(ctx, primaryRequest(p, d, "check")) != nil {
		return zero, ErrPrimaryChanged
	}
	if current, err := s.Store.HAPrimary(ctx, id); err != nil || current != p {
		return zero, ErrPrimaryChanged
	}
	if current, err := s.currentSwitch(ctx, p.ID); err != nil || current.ID != "" {
		return zero, ErrPrimaryChanged
	}
	return p, nil
}

func (s Reservations) StopPrimary(ctx context.Context, id string) error {
	p, err := s.Store.HAPrimary(ctx, id)
	if err != nil {
		return err
	}
	return s.stopPrimary(ctx, p)
}

func (s Reservations) stopPrimary(ctx context.Context, p contracts.HAPrimary) error {
	if p.State == "stopped" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 105*time.Second)
	defer cancel()
	if p.State != "stopping" {
		next := p
		next.State, next.UpdatedAt = "stopping", time.Now().UTC()
		if err := s.Store.UpdateHAPrimary(ctx, p, next); err != nil {
			if p.State == "running" && errors.Is(err, store.ErrHAConflict) {
				return store.ErrHAConflict
			}
			return ErrPrimaryCleanup
		}
		p = next
	}
	// Do not require a live quorum, unexpired certificates, or a usable
	// project password to shut down an already running database.
	d, err := s.Store.HADCS(ctx, p.DCSID)
	if err != nil || d.ServerID != p.ServerID || d.WorkspaceID != p.WorkspaceID || d.ManifestSHA256 != p.ManifestSHA256 {
		return ErrPrimaryCleanup
	}
	x, err := s.dcsInputs(ctx, d)
	if err != nil {
		return ErrPrimaryCleanup
	}
	req := contracts.HADCSRequest{ID: d.ID, Action: "stop", Workspace: workspaceRequest(x.server, x.allocation, x.workspace, 0, "check"), Trust: trustRequest(x.trust, x.server, 0, "check")}
	if s.Agent.ApplyHAPrimary(ctx, primaryRequest(p, req, "stop")) != nil {
		return ErrPrimaryCleanup
	}
	next := p
	next.State, next.UpdatedAt = "stopped", time.Now().UTC()
	if s.Store.UpdateHAPrimary(ctx, p, next) != nil {
		return ErrPrimaryCleanup
	}
	return nil
}

func (s Reservations) ReconcilePrimaries(ctx context.Context, now time.Time) error {
	rows, err := s.Store.HAPrimaries(ctx)
	if err != nil {
		return err
	}
	for _, p := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.State == "stopping" || p.State == "starting" && !now.Before(p.CreatedAt.Add(primaryTimeout)) {
			if s.stopPrimary(ctx, p) != nil {
				err = ErrPrimaryCleanup
			}
		}
	}
	return err
}

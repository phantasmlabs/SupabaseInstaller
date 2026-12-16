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

type SeedStore interface {
	BeginHASeed(context.Context, contracts.HASeed) error
	CompleteHASeed(context.Context, contracts.HASeed, contracts.HASeed) error
	HASeed(context.Context, string) (contracts.HASeed, error)
	HASeeds(context.Context) ([]contracts.HASeed, error)
}

var (
	ErrSeedFailed  = errors.New("database initialization not confirmed")
	ErrSeedChanged = errors.New("database identity not confirmed")
)

// Resolve the current verified quorum. A restart changes its operation ID,
// never the workspace or the original identity of the database.
func (s Reservations) seedTarget(ctx context.Context, id string) (contracts.HADCSRequest, error) {
	var zero contracts.HADCSRequest
	rows, err := s.Store.HADCSs(ctx)
	if err != nil {
		return zero, err
	}
	for _, d := range rows {
		if d.ServerID != id || d.State != "running" {
			continue
		}
		if _, err = s.VerifyDCS(ctx, d.ID); err != nil {
			return zero, ErrSeedChanged
		}
		x, err := s.dcsInputs(ctx, d)
		if err != nil {
			return zero, err
		}
		return contracts.HADCSRequest{ID: d.ID, Action: "check", Workspace: workspaceRequest(x.server, x.allocation, x.workspace, 0, "check"), Trust: trustRequest(x.trust, x.server, 0, "check")}, nil
	}
	return zero, store.ErrHAConflict
}
func seedMatches(seed contracts.HASeed, d contracts.HADCSRequest) bool {
	return seed.WorkspaceID == d.Workspace.ID && seed.ServerID == d.Workspace.ServerID && seed.ManifestSHA256 == d.Workspace.ManifestSHA256
}

func (s Reservations) VerifySeed(ctx context.Context, id string) (contracts.HASeed, error) {
	var zero contracts.HASeed
	seed, err := s.Store.HASeed(ctx, id)
	if err != nil {
		return zero, err
	}
	d, err := s.seedTarget(ctx, id)
	if err != nil {
		return zero, err
	}
	if seed.State != "initialized" || !seedMatches(seed, d) {
		return zero, store.ErrHAConflict
	}
	got, err := s.Agent.ApplyHASeed(ctx, contracts.HASeedRequest{RequireTLS: true, ID: seed.ID, DCS: d, Action: "check"})
	if err != nil || got != seed.SystemID || !contracts.ValidPGSystemID(got) {
		return zero, ErrSeedChanged
	}
	return seed, nil
}

func (s Reservations) InitializeSeed(ctx context.Context, id string) (contracts.HASeed, bool, error) {
	var zero contracts.HASeed
	seed, err := s.Store.HASeed(ctx, id)
	fresh := errors.Is(err, store.ErrNotFound)
	if err != nil && !fresh {
		return zero, false, err
	}
	if seed.State == "initialized" {
		verified, err := s.VerifySeed(ctx, id)
		return verified, false, err
	}
	d, err := s.seedTarget(ctx, id)
	if err != nil {
		return zero, false, err
	}
	now := time.Now().UTC()
	if fresh {
		var b [16]byte
		rand.Read(b[:])
		seed = contracts.HASeed{ID: hex.EncodeToString(b[:]), ServerID: id, WorkspaceID: d.Workspace.ID, DCSID: d.ID, ManifestSHA256: d.Workspace.ManifestSHA256, State: "initializing", CreatedAt: now, UpdatedAt: now}
	}
	if !seedMatches(seed, d) || seed.State != "initializing" || !d.Trust.ExpiresAt.After(now.Add(10*time.Minute)) {
		return zero, false, store.ErrHAConflict
	}
	req := contracts.HASeedRequest{RequireTLS: true, ID: seed.ID, DCS: d, Action: "probe"}
	if !fresh {
		// A lost final reply should normally need no further credential delivery.
		check := req
		check.Action = "check"
		if system, err := s.Agent.ApplyHASeed(ctx, check); err == nil {
			return s.finishSeed(ctx, seed, system)
		}
	}
	if _, err = s.Agent.ApplyHASeed(ctx, req); err != nil {
		if errors.Is(err, nodes.ErrHASeedUnsupported) {
			return zero, false, err
		}
		return zero, false, ErrSeedFailed
	}
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return zero, false, err
	}
	if server.State != "prepared" || server.ManifestSHA256 != seed.ManifestSHA256 {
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
	if fresh {
		if err = s.Store.BeginHASeed(ctx, seed); err != nil {
			return zero, false, err
		}
	}
	req.Action, req.Password, req.JWTSecret = "initialize", keys.DatabasePassword, keys.JWTSecret
	system, err := s.Agent.ApplyHASeed(ctx, req)
	if err != nil {
		return zero, false, ErrSeedFailed
	}
	// Read back from a fresh, read-only container before committing the receipt.
	check := contracts.HASeedRequest{RequireTLS: true, ID: seed.ID, DCS: d, Action: "check"}
	got, err := s.Agent.ApplyHASeed(ctx, check)
	if err != nil || got != system {
		return zero, false, ErrSeedChanged
	}
	return s.finishSeed(ctx, seed, system)
}
func (s Reservations) finishSeed(ctx context.Context, seed contracts.HASeed, system string) (contracts.HASeed, bool, error) {
	if !contracts.ValidPGSystemID(system) {
		return contracts.HASeed{}, false, ErrSeedChanged
	}
	complete := seed
	complete.State = "initialized"
	complete.SystemID = system
	complete.UpdatedAt = time.Now().UTC()
	if err := s.Store.CompleteHASeed(ctx, seed, complete); err != nil {
		if saved, e := s.Store.HASeed(ctx, seed.ServerID); e == nil && saved.ID == seed.ID && saved.State == "initialized" && saved.SystemID == system {
			return saved, false, nil
		}
		return contracts.HASeed{}, false, err
	}
	return complete, true, nil
}

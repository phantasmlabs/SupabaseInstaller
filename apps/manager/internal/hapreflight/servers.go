package hapreflight

import (
	"context"
	"errors"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

type ServerStore interface {
	HABackupPolicy(context.Context, string) (store.HABackupPolicy, error)
	SaveHABackupPolicy(context.Context, store.HABackupPolicy) error
	HAPurgePlan(context.Context, store.HAShutdown) (store.HAPurge, error)
	BeginHAPurge(context.Context, store.HAPurge) error
	AckHAPurge(context.Context, store.HAPurge, int) error
	PendingHAPurges(context.Context) ([]store.HAShutdown, error)
	RequestHAShutdown(context.Context, store.HAShutdown) error
	PendingHAShutdowns(context.Context) ([]store.HAShutdown, error)
	NextHAShutdown(context.Context, store.HAShutdown) (string, string, error)
	HAMaintenanceStatus(context.Context) (store.HAMaintenanceStatus, error)
	RequestHARuntimeCleanup(context.Context, store.HAShutdown) error
	HoldHA(context.Context, string, string) error
	ReleaseHAHold(context.Context, string, string) error
	PrepareHAServer(context.Context, contracts.HAServer, contracts.HAPreflightReport, secrets.Envelope) error
	HAServerEnvelope(context.Context, contracts.HAServer) (secrets.Envelope, error)
	HAServer(context.Context, string) (contracts.HAServer, error)
	HAServers(context.Context) ([]contracts.HAServer, error)
	CheckHAServer(context.Context, contracts.HAServer, contracts.HAPreflightReport) error
	RetireHAServer(context.Context, string) error
}

// Do not regenerate keys on retries. Authentication failure must not turn a
// previously prepared identity into a new project with different credentials.
func (s Reservations) checkServerKeys(ctx context.Context, current contracts.HAServer) error {
	envelope, err := s.Store.HAServerEnvelope(ctx, current)
	if err != nil {
		return err
	}
	_, err = s.Cipher.OpenHAServerEnvelope(current, envelope)
	return err
}

// PrepareServer binds the allocation exactly once. A retry can retrieve a
// lost receipt even if a peer went offline after commit. Only VerifyServer
// may claim that a previously prepared manifest still passes the live checks.
func (s Reservations) PrepareServer(ctx context.Context, id, slug string) (contracts.HAServer, bool, error) {
	var empty contracts.HAServer
	if !contracts.ValidServerSlug(slug) {
		return empty, false, ErrInvalid
	}
	replay := func(current contracts.HAServer) (contracts.HAServer, bool, error) {
		if current.State != "prepared" || current.Slug != slug || current.AllocationID != id {
			return empty, false, store.ErrHAConflict
		}
		if err := s.checkServerKeys(ctx, current); err != nil {
			return empty, false, err
		}
		return current, false, nil
	}
	if current, err := s.Store.HAServer(ctx, id); err == nil {
		return replay(current)
	} else if !errors.Is(err, store.ErrNotFound) {
		return empty, false, err
	}
	allocation, report, err := s.observeAllocation(ctx, id)
	if err != nil {
		return empty, false, err
	}
	manifest, err := habootstrap.NewServer(allocation, slug, time.Now().UTC())
	if err != nil {
		return empty, false, err
	}
	envelope, err := s.Cipher.NewHAServerEnvelope(manifest)
	if err != nil {
		return empty, false, err
	}
	if err := s.Store.PrepareHAServer(ctx, manifest, report, envelope); err != nil {
		// Another concurrent request may have committed while checking peers.
		if current, readErr := s.Store.HAServer(ctx, id); readErr == nil {
			return replay(current)
		}
		return empty, false, err
	}
	return manifest, true, nil
}

func (s Reservations) VerifyServer(ctx context.Context, id string) (contracts.HAServer, error) {
	var empty contracts.HAServer
	current, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return empty, err
	}
	if current.State != "prepared" {
		return empty, store.ErrNotFound
	}
	if err := s.checkServerKeys(ctx, current); err != nil {
		return empty, err
	}
	allocation, report, err := s.observeAllocation(ctx, id)
	if err != nil {
		return empty, err
	}
	if err := habootstrap.ValidateServer(current, allocation); err != nil {
		return empty, err
	}
	if err := s.Store.CheckHAServer(ctx, current, report); err != nil {
		return empty, err
	}
	return current, nil
}

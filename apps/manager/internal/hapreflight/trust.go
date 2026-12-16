package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/hapki"
)

type TrustStore interface {
	BeginHATrust(context.Context, contracts.HAServer, contracts.HAPreflightReport, contracts.HATrust) error
	HATrust(context.Context, string) (contracts.HATrust, error)
	HATrusts(context.Context) ([]contracts.HATrust, error)
	UpdateHATrust(context.Context, contracts.HATrust, contracts.HATrust) error
}

var (
	ErrTrustFailed  = errors.New("HA certificate installation failed")
	ErrTrustChanged = errors.New("HA certificates could not be verified")
	ErrTrustCleanup = errors.New("HA certificate cleanup incomplete")
)

const trustTimeout = 40 * time.Second

func trustRequest(t contracts.HATrust, server contracts.HAServer, i int, action string) contracts.HATrustRequest {
	m := t.Members[i]
	return contracts.HATrustRequest{ID: t.ID, ServerID: t.ServerID, Scope: server.Scope, ManifestSHA256: t.ManifestSHA256,
		NodeID: m.NodeID, Seat: m.Seat, Generation: server.Members[i].Generation, SHA256: m.SHA256, ExpiresAt: t.ExpiresAt, Action: action}
}

// Only the service identities for this node are distributed. In
// particular, no CA key, probe, replacement or project credentials travel.
func issueTrust(server contracts.HAServer, now time.Time) (contracts.HATrust, [3]map[string][]byte, func(), error) {
	var files [3]map[string][]byte
	bundle, err := hapki.IssueMembers(server.Scope, now)
	if err != nil {
		return contracts.HATrust{}, files, nil, err
	}
	postgres, err := hapki.IssuePostgres(server.Scope, now)
	if err != nil {
		bundle.Clear()
		return contracts.HATrust{}, files, nil, err
	}
	var id [16]byte
	rand.Read(id[:])
	t := contracts.HATrust{ID: hex.EncodeToString(id[:]), ServerID: server.ID, ManifestSHA256: server.ManifestSHA256,
		State: "installing", CreatedAt: now, UpdatedAt: now, ExpiresAt: hapki.ExpiresAt(now)}
	for i, member := range bundle.Members {
		files[i] = maps.Clone(member.Etcd)
		maps.Copy(files[i], member.Patroni)
		maps.Copy(files[i], postgres[i])
		m := server.Members[i]
		t.Members[i] = contracts.HATrustMember{Seat: m.Seat, NodeID: m.NodeID, State: "pending", SHA256: contracts.HATrustDigest(files[i])}
	}
	return t, files, func() {
		bundle.Clear()
		for _, set := range files {
			for _, pem := range set {
				clear(pem)
			}
			clear(set)
		}
	}, nil
}

// Observe the immutable Server identity as well as the current three Agents.
// Begin and finalization each recheck ownership in the store transaction.
func (s Reservations) observeServer(ctx context.Context, id string) (contracts.HAServer, contracts.HAAllocation, contracts.HAPreflightReport, error) {
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return contracts.HAServer{}, contracts.HAAllocation{}, contracts.HAPreflightReport{}, err
	}
	if server.State != "prepared" {
		return contracts.HAServer{}, contracts.HAAllocation{}, contracts.HAPreflightReport{}, store.ErrHAConflict
	}
	if err = s.checkServerKeys(ctx, server); err != nil {
		return contracts.HAServer{}, contracts.HAAllocation{}, contracts.HAPreflightReport{}, err
	}
	a, report, err := s.observeAllocation(ctx, id)
	if err != nil {
		return contracts.HAServer{}, contracts.HAAllocation{}, contracts.HAPreflightReport{}, err
	}
	preview, err := habootstrap.ServerDatabase(server, a)
	if err != nil {
		return contracts.HAServer{}, contracts.HAAllocation{}, contracts.HAPreflightReport{}, store.ErrHAConflict
	}
	if _, err = haconfig.WorkspaceTLS(preview); err != nil {
		return contracts.HAServer{}, contracts.HAAllocation{}, contracts.HAPreflightReport{}, store.ErrHAConflict
	}
	return server, a, report, nil
}

func (s Reservations) InstallTrust(ctx context.Context, id string) (contracts.HATrust, bool, error) {
	var empty contracts.HATrust
	active, err := s.Store.HATrusts(ctx)
	if err != nil {
		return empty, false, err
	}
	for _, op := range active {
		if op.ServerID == id {
			// A lost HTTP reply must never rotate a previously published key.
			if op.State != "installed" {
				return empty, false, store.ErrHAConflict
			}
			t, err := s.VerifyTrust(ctx, op.ID)
			return t, false, err
		}
	}
	server, _, report, err := s.observeServer(ctx, id)
	if err != nil {
		return empty, false, err
	}
	select {
	case s.Checks.slots <- struct{}{}:
		defer func() { <-s.Checks.slots }()
	default:
		return empty, false, ErrBusy
	}
	ctx, cancel := context.WithTimeout(ctx, trustTimeout)
	defer cancel()
	op, files, wipe, err := issueTrust(server, time.Now().UTC())
	if err != nil {
		return empty, false, ErrTrustFailed
	}
	defer wipe()
	// Probe every Agent before sending even one credential to a mixed fleet.
	for i := range op.Members {
		probe := trustRequest(op, server, i, "probe")
		// Old Agents reject unknown fields before any private material is sent.
		probe.RequirePostgres = true
		err = s.Agent.ApplyHATrust(ctx, probe)
		if errors.Is(err, nodes.ErrHATrustUnsupported) {
			return empty, false, err
		}
		if err != nil {
			return empty, false, ErrTrustFailed
		}
	}
	if err = s.Store.BeginHATrust(ctx, server, report, op); err != nil {
		return empty, false, err
	}
	installed, err := s.deliverTrust(ctx, server, op, files)
	if err == nil {
		return installed, true, nil
	}
	// Include every recipient, even one that never replied. The Agent
	// remembers removal so that a delayed installation cannot resurrect it.
	if err = s.RemoveTrust(context.WithoutCancel(ctx), op.ID); err != nil {
		return empty, false, ErrTrustCleanup
	}
	return empty, false, ErrTrustFailed
}

func (s Reservations) deliverTrust(ctx context.Context, server contracts.HAServer, t contracts.HATrust, files [3]map[string][]byte) (contracts.HATrust, error) {
	for i := range t.Members {
		req := trustRequest(t, server, i, "install")
		req.Files = files[i]
		if err := s.Agent.ApplyHATrust(ctx, req); err != nil {
			return t, err
		}
		if err := s.Agent.ApplyHATrust(ctx, trustRequest(t, server, i, "check")); err != nil {
			return t, err
		}
		next := t
		next.Members[i].State = "verified"
		next.UpdatedAt = time.Now().UTC()
		if i == len(t.Members)-1 {
			next.State = "installed"
		}
		if err := s.Store.UpdateHATrust(ctx, t, next); err != nil {
			return t, err
		}
		t = next
	}
	return t, nil
}

func (s Reservations) VerifyTrust(ctx context.Context, id string) (contracts.HATrust, error) {
	var empty contracts.HATrust
	op, err := s.Store.HATrust(ctx, id)
	if err != nil {
		return empty, err
	}
	if op.State != "installed" || !op.ExpiresAt.After(time.Now()) {
		return empty, ErrTrustChanged
	}
	server, err := s.VerifyServer(ctx, op.ServerID)
	if err != nil {
		return empty, err
	}
	if server.ManifestSHA256 != op.ManifestSHA256 {
		return empty, ErrTrustChanged
	}
	for i := range op.Members {
		if s.Agent.ApplyHATrust(ctx, trustRequest(op, server, i, "check")) != nil {
			return empty, ErrTrustChanged
		}
	}
	current, err := s.Store.HATrust(ctx, id)
	if err != nil || current != op || !op.ExpiresAt.After(time.Now()) {
		return empty, ErrTrustChanged
	}
	return current, nil
}

func (s Reservations) RemoveTrust(ctx context.Context, id string) error {
	op, err := s.Store.HATrust(ctx, id)
	if err != nil {
		return err
	}
	return s.removeTrust(ctx, op)
}

func (s Reservations) removeTrust(ctx context.Context, op contracts.HATrust) error {
	if op.State == "removed" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	server, err := s.Store.HAServer(ctx, op.ServerID)
	if err != nil || server.ManifestSHA256 != op.ManifestSHA256 {
		return ErrTrustCleanup
	}
	if op.State != "removing" {
		next := op
		next.State = "removing"
		next.UpdatedAt = time.Now().UTC()
		if err = s.Store.UpdateHATrust(ctx, op, next); err != nil {
			return ErrTrustCleanup
		}
		op = next
	}
	next := op
	var group sync.WaitGroup
	for i, m := range op.Members {
		if m.State == "removed" {
			continue
		}
		group.Go(func() {
			if s.Agent.ApplyHATrust(ctx, trustRequest(op, server, i, "remove")) == nil {
				next.Members[i].State = "removed"
			}
		})
	}
	group.Wait()
	next.State = "removed"
	for _, m := range next.Members {
		if m.State != "removed" {
			next.State = "removing"
		}
	}
	if next != op {
		next.UpdatedAt = time.Now().UTC()
		if s.Store.UpdateHATrust(ctx, op, next) != nil {
			return ErrTrustCleanup
		}
	}
	if next.State != "removed" {
		return ErrTrustCleanup
	}
	return nil
}

// Never resume distribution after a crash. Only the owner of the original
// short-lived request had the keys. CAS protects a concurrent completion.
func (s Reservations) ReconcileTrust(ctx context.Context, now time.Time) error {
	list, err := s.Store.HATrusts(ctx)
	if err != nil {
		return err
	}
	result := s.reconcileRotations(ctx, now)
	for _, op := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if op.State == "installed" && !now.Before(op.ExpiresAt) {
			if db, ok := s.Store.(interface {
				TrustPinnedByReload(context.Context, string) (bool, error)
			}); ok {
				pinned, e := db.TrustPinnedByReload(ctx, op.ID)
				if e != nil {
					return e
				}
				if pinned {
					continue
				}
			}
		}
		if op.State == "removing" || (op.State == "installing" && !now.Before(op.CreatedAt.Add(trustTimeout))) || !now.Before(op.ExpiresAt) {
			if s.removeTrust(ctx, op) != nil {
				result = ErrTrustCleanup
			}
		}
	}
	return result
}

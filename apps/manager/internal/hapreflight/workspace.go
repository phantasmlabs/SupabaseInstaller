package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type WorkspaceStore interface {
	BeginHAWorkspace(context.Context, contracts.HAServer, contracts.HAPreflightReport, contracts.HAWorkspace) error
	HAWorkspace(context.Context, string) (contracts.HAWorkspace, error)
	HAWorkspaces(context.Context) ([]contracts.HAWorkspace, error)
	UpdateHAWorkspace(context.Context, contracts.HAWorkspace, contracts.HAWorkspace) error
}

var (
	ErrWorkspaceFailed  = errors.New("HA workspace preparation failed")
	ErrWorkspaceChanged = errors.New("workspace no longer matches the empty database configuration")
	ErrWorkspaceCleanup = errors.New("HA workspace cleanup incomplete")
)

const workspaceTimeout = 40 * time.Second

func workspaceRequest(server contracts.HAServer, a contracts.HAAllocation, w contracts.HAWorkspace, i int, action string) contracts.HAWorkspaceRequest {
	m := server.Members[i]
	return contracts.HAWorkspaceRequest{ID: w.ID, ServerID: server.ID, Scope: server.Scope, ManifestSHA256: w.ManifestSHA256,
		Seat: m.Seat, NodeID: m.NodeID, Generation: m.Generation, Action: action, SHA256: w.Members[i].SHA256,
		Replication: a.Plan.Replication, MaxConnections: a.Plan.Budget.MaxConnections, Placements: placements(a.Plan)}
}

func newWorkspace(server contracts.HAServer, a contracts.HAAllocation) (contracts.HAWorkspace, error) {
	var id [16]byte
	rand.Read(id[:])
	now := time.Now().UTC()
	w := contracts.HAWorkspace{ID: hex.EncodeToString(id[:]), ServerID: server.ID, ManifestSHA256: server.ManifestSHA256,
		State: "preparing", CreatedAt: now, UpdatedAt: now}
	for i, m := range server.Members {
		files, err := workspaceRequest(server, a, w, i, "prepare").Files()
		if err != nil {
			return contracts.HAWorkspace{}, store.ErrHAConflict
		}
		w.Members[i] = contracts.HAWorkspaceMember{Seat: m.Seat, NodeID: m.NodeID, State: "pending", SHA256: contracts.HAWorkspaceDigest(files)}
	}
	return w, nil
}

func (s Reservations) PrepareWorkspace(ctx context.Context, id string) (contracts.HAWorkspace, bool, error) {
	var empty contracts.HAWorkspace
	active, err := s.Store.HAWorkspaces(ctx)
	if err != nil {
		return empty, false, err
	}
	for _, w := range active {
		if w.ServerID != id {
			continue
		}
		if w.State != "ready" {
			return empty, false, store.ErrHAConflict
		}
		verified, err := s.VerifyWorkspace(ctx, w.ID)
		return verified, false, err
	}
	server, a, report, err := s.observeServer(ctx, id)
	if err != nil {
		return empty, false, err
	}
	select {
	case s.Checks.slots <- struct{}{}:
		defer func() { <-s.Checks.slots }()
	default:
		return empty, false, ErrBusy
	}
	ctx, cancel := context.WithTimeout(ctx, workspaceTimeout)
	defer cancel()
	w, err := newWorkspace(server, a)
	if err != nil {
		return empty, false, err
	}
	for i := range w.Members {
		err = s.Agent.ApplyHAWorkspace(ctx, workspaceRequest(server, a, w, i, "probe"))
		if errors.Is(err, nodes.ErrHAWorkspaceUnsupported) {
			return empty, false, err
		}
		if err != nil {
			return empty, false, ErrWorkspaceFailed
		}
	}
	if err = s.Store.BeginHAWorkspace(ctx, server, report, w); err != nil {
		return empty, false, err
	}
	result, err := s.writeWorkspace(ctx, server, a, w)
	if err == nil {
		return result, true, nil
	}
	// A timeout is not evidence that a node did not publish. Remove the
	// exact operation on all three nodes, including unacknowledged ones.
	if s.RemoveWorkspace(context.WithoutCancel(ctx), w.ID) != nil {
		return empty, false, ErrWorkspaceCleanup
	}
	return empty, false, ErrWorkspaceFailed
}

func (s Reservations) writeWorkspace(ctx context.Context, server contracts.HAServer, a contracts.HAAllocation, w contracts.HAWorkspace) (contracts.HAWorkspace, error) {
	for i := range w.Members {
		if err := s.Agent.ApplyHAWorkspace(ctx, workspaceRequest(server, a, w, i, "prepare")); err != nil {
			return w, err
		}
	}
	// Read back all three after the last publish. Never count a prepare
	// acknowledgement as a verification of directory contents.
	for i := range w.Members {
		if err := s.Agent.ApplyHAWorkspace(ctx, workspaceRequest(server, a, w, i, "check")); err != nil {
			return w, err
		}
		next := w
		next.Members[i].State = "verified"
		next.UpdatedAt = time.Now().UTC()
		if i == len(w.Members)-1 {
			next.State = "ready"
		}
		if err := s.Store.UpdateHAWorkspace(ctx, w, next); err != nil {
			return w, err
		}
		w = next
	}
	return w, nil
}

func (s Reservations) VerifyWorkspace(ctx context.Context, id string) (contracts.HAWorkspace, error) {
	var empty contracts.HAWorkspace
	w, err := s.Store.HAWorkspace(ctx, id)
	if err != nil {
		return empty, err
	}
	if w.State != "ready" {
		return empty, ErrWorkspaceChanged
	}
	server, a, report, err := s.observeServer(ctx, w.ServerID)
	if err != nil {
		return empty, err
	}
	if server.ManifestSHA256 != w.ManifestSHA256 {
		return empty, ErrWorkspaceChanged
	}
	for i := range w.Members {
		if s.Agent.ApplyHAWorkspace(ctx, workspaceRequest(server, a, w, i, "check")) != nil {
			return empty, ErrWorkspaceChanged
		}
	}
	if err := s.Store.CheckHAServer(ctx, server, report); err != nil {
		return empty, err
	}
	current, err := s.Store.HAWorkspace(ctx, id)
	if err != nil || current != w {
		return empty, ErrWorkspaceChanged
	}
	return current, nil
}

func (s Reservations) RemoveWorkspace(ctx context.Context, id string) error {
	w, err := s.Store.HAWorkspace(ctx, id)
	if err != nil {
		return err
	}
	return s.removeWorkspace(ctx, w)
}

func (s Reservations) removeWorkspace(ctx context.Context, w contracts.HAWorkspace) error {
	if w.State == "removed" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	server, err := s.Store.HAServer(ctx, w.ServerID)
	if err != nil || server.ManifestSHA256 != w.ManifestSHA256 {
		return ErrWorkspaceCleanup
	}
	a, err := s.Store.HAAllocation(ctx, w.ServerID)
	if err != nil || a.State != "allocated" || a.ConfigSHA256 != server.ConfigSHA256 {
		return ErrWorkspaceCleanup
	}
	// Preserve the complete set if any ready seat is already in use. The
	// Agent independently repeats all safety checks under its local lock.
	if w.State == "ready" {
		for i := range w.Members {
			if s.Agent.ApplyHAWorkspace(ctx, workspaceRequest(server, a, w, i, "check")) != nil {
				return ErrWorkspaceChanged
			}
		}
	}
	if w.State != "removing" {
		next := w
		next.State = "removing"
		next.UpdatedAt = time.Now().UTC()
		if s.Store.UpdateHAWorkspace(ctx, w, next) != nil {
			return ErrWorkspaceCleanup
		}
		w = next
	}
	next := w
	var wg sync.WaitGroup
	for i, m := range w.Members {
		if m.State == "removed" {
			continue
		}
		wg.Go(func() {
			if s.Agent.ApplyHAWorkspace(ctx, workspaceRequest(server, a, w, i, "remove")) == nil {
				next.Members[i].State = "removed"
			}
		})
	}
	wg.Wait()
	next.State = "removed"
	for _, m := range next.Members {
		if m.State != "removed" {
			next.State = "removing"
		}
	}
	if next != w {
		next.UpdatedAt = time.Now().UTC()
		if s.Store.UpdateHAWorkspace(ctx, w, next) != nil {
			return ErrWorkspaceCleanup
		}
	}
	if next.State != "removed" {
		return ErrWorkspaceCleanup
	}
	return nil
}

// Ready workspaces are durable, including across certificate renewals.
func (s Reservations) ReconcileWorkspaces(ctx context.Context, now time.Time) error {
	active, err := s.Store.HAWorkspaces(ctx)
	if err != nil {
		return err
	}
	var result error
	for _, w := range active {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if w.State == "removing" || (w.State == "preparing" && !now.Before(w.CreatedAt.Add(workspaceTimeout))) {
			if s.removeWorkspace(ctx, w) != nil {
				result = ErrWorkspaceCleanup
			}
		}
	}
	return result
}

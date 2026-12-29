package hapreflight

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type workspaceFixture struct {
	allocationFixture
	op         contracts.HAWorkspace
	server     contracts.HAServer
	mu         sync.Mutex
	removed    [3]int
	offline    bool
	concurrent bool
}

func (f *workspaceFixture) HAWorkspaces(context.Context) ([]contracts.HAWorkspace, error) {
	return []contracts.HAWorkspace{f.op}, nil
}
func (f *workspaceFixture) HAServer(context.Context, string) (contracts.HAServer, error) {
	return f.server, nil
}
func (f *workspaceFixture) UpdateHAWorkspace(_ context.Context, before, after contracts.HAWorkspace) error {
	if f.concurrent {
		f.op.State = "ready"
	}
	if before != f.op {
		return store.ErrHAConflict
	}
	f.op = after
	return nil
}
func (f *workspaceFixture) ApplyHAWorkspace(_ context.Context, r contracts.HAWorkspaceRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Action != "remove" || r.ID != f.op.ID || r.ManifestSHA256 != f.op.ManifestSHA256 || f.op.State != "removing" {
		panic("unexpected work performed by cleanup worker")
	}
	f.removed[r.Seat[0]-'A']++
	if r.Seat == "C" && f.offline {
		return errors.New("unavailable")
	}
	return nil
}

func TestReconcileWorkspacesNeverExpiresReadyOrResumesPrepare(t *testing.T) {
	now := time.Now().UTC()
	f := &workspaceFixture{offline: true}
	f.server = contracts.HAServer{ID: "server", ManifestSHA256: "same", ConfigSHA256: "config"}
	f.saved = contracts.HAAllocation{ID: "server", State: "allocated", ConfigSHA256: "config"}
	for i := range f.server.Members {
		f.server.Members[i].Seat = string(rune('A' + i))
	}
	f.op = contracts.HAWorkspace{ID: "attempt", ServerID: "server", ManifestSHA256: "same", State: "preparing", CreatedAt: now}
	s := Reservations{Store: f, Agent: f}
	deadline := now.Add(workspaceTimeout)
	if s.ReconcileWorkspaces(t.Context(), deadline.Add(-time.Nanosecond)) != nil || f.removed != [3]int{} {
		t.Fatal("interrupted live operation")
	}
	f.concurrent = true
	if !errors.Is(s.ReconcileWorkspaces(t.Context(), deadline), ErrWorkspaceCleanup) || f.removed != [3]int{} {
		t.Fatal("removed a concurrent completion")
	}
	f.concurrent = false
	if s.ReconcileWorkspaces(t.Context(), now.AddDate(1, 0, 0)) != nil || f.removed != [3]int{} {
		t.Fatal("removed durable ready workspace")
	}
	f.op.State = "preparing"
	if !errors.Is(s.ReconcileWorkspaces(t.Context(), deadline), ErrWorkspaceCleanup) || f.removed != [3]int{1, 1, 1} || f.op.State != "removing" {
		t.Fatal("interrupted preparation not rolled back on every seat")
	}
	f.offline = false
	if s.ReconcileWorkspaces(t.Context(), deadline) != nil || f.removed != [3]int{1, 1, 2} || f.op.State != "removed" {
		t.Fatal("failed to resume only the unfinished cleanup")
	}
}

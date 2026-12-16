package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"supabase-manager/internal/contracts"
)

func workspaceFixture(server contracts.HAServer, attempt int) contracts.HAWorkspace {
	now := time.Now().UTC()
	op := contracts.HAWorkspace{
		ID: fmt.Sprintf("%032x", 10000+attempt), ServerID: server.ID, ManifestSHA256: server.ManifestSHA256,
		State: "preparing", CreatedAt: now, UpdatedAt: now,
	}
	for i, seat := range server.Members {
		op.Members[i] = contracts.HAWorkspaceMember{Seat: seat.Seat, NodeID: seat.NodeID,
			State: "pending", SHA256: fmt.Sprintf("%064x", attempt*3+i)}
	}
	return op
}

func workspaceTransition(op contracts.HAWorkspace, state, progress string) contracts.HAWorkspace {
	op.State, op.UpdatedAt = state, time.Now().UTC()
	if progress != "" {
		for i := range op.Members {
			op.Members[i].State = progress
		}
	}
	return op
}

func moveWorkspace(t *testing.T, s *Store, op contracts.HAWorkspace, state, progress string) contracts.HAWorkspace {
	t.Helper()
	next := workspaceTransition(op, state, progress)
	if err := s.UpdateHAWorkspace(t.Context(), op, next); err != nil {
		t.Fatalf("transition %s to %s: %v", op.State, state, err)
	}
	return next
}

func TestHAWorkspaceUpgradeRestartAndTrustRotation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	server, report, trust := readyTrust(t, s)
	if err := s.BeginHATrust(ctx, server, report, trust); err != nil {
		t.Fatal(err)
	}
	installed := moveTrust(t, s, trust, "installed", "verified")
	// Simulate a 028 database with a live certificate installation.
	if _, err := s.DB().Exec(dropDCS + `DROP TRIGGER ha_workspace_before_server_retirement;
 DROP TABLE ha_workspaces;
 DELETE FROM schema_migrations WHERE version=29`); err != nil {
		t.Fatal(err)
	}
	restart := func() {
		t.Helper()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	restart()
	if got, err := s.HATrust(ctx, trust.ID); err != nil || got != installed {
		t.Fatalf("migration changed certificate ownership: %v", err)
	}
	op := workspaceFixture(server, 1)
	if _, err := s.HAWorkspace(ctx, op.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("migration fabricated a workspace")
	}
	if err := s.BeginHAWorkspace(ctx, server, report, op); err != nil {
		t.Fatal(err)
	}
	partial := op
	partial.Members[2].State = "verified"
	if err := s.UpdateHAWorkspace(ctx, op, partial); err != nil {
		t.Fatal(err)
	}
	restart()
	defer s.Close()
	if rows, err := s.HAWorkspaces(ctx); err != nil || len(rows) != 1 || rows[0] != partial {
		t.Fatalf("partial preparation lost: %v", err)
	}
	// Cleanup of the old attempt must cover every member, including a
	// pending member whose preparation may have completed without a reply.
	removing := moveWorkspace(t, s, partial, "removing", "")
	next := removing
	next.Members[0].State = "removed"
	if err := s.UpdateHAWorkspace(ctx, removing, next); err != nil {
		t.Fatal(err)
	}
	retry := workspaceFixture(server, 2)
	requireHAConflict(t, s.BeginHAWorkspace(ctx, server, report, retry))
	removed := moveWorkspace(t, s, next, "removed", "removed")
	requireHAConflict(t, s.BeginHAWorkspace(ctx, server, report, op))
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, removed, next))
	if err := s.BeginHAWorkspace(ctx, server, report, retry); err != nil {
		t.Fatal(err)
	}
	ready := moveWorkspace(t, s, retry, "ready", "verified")
	oldTrustCleanup := moveTrust(t, s, installed, "removing", "")
	moveTrust(t, s, oldTrustCleanup, "removed", "removed")
	requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
	trust.ID = fmt.Sprintf("%032x", 9002)
	if err := s.BeginHATrust(ctx, server, report, trust); err != nil {
		t.Fatal(err)
	}
	fresh := moveTrust(t, s, trust, "installed", "verified")
	if rows, err := s.HAWorkspaces(ctx); err != nil || len(rows) != 1 || rows[0] != ready {
		t.Fatalf("certificate rotation changed the workspace: %v", err)
	}
	workspaceCleanup := moveWorkspace(t, s, ready, "removing", "")
	moveWorkspace(t, s, workspaceCleanup, "removed", "removed")
	requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
	if got, err := s.HATrust(ctx, trust.ID); err != nil || got != fresh {
		t.Fatal("workspace cleanup changed certificate status")
	}
	trustCleanup := moveTrust(t, s, fresh, "removing", "")
	moveTrust(t, s, trustCleanup, "removed", "removed")
	if err := s.RetireHAServer(ctx, server.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseHAAllocation(ctx, server.ID); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.HAWorkspaces(ctx); err != nil || len(rows) != 0 {
		t.Fatal("removed workspaces still active")
	}
	if got, err := s.HAWorkspace(ctx, op.ID); err != nil || got != removed {
		t.Fatalf("removed receipt unavailable after release: %v", err)
	}
	if err := s.BeginHAWorkspace(ctx, server, report, workspaceFixture(server, 3)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted retired server: %v", err)
	}
}

func TestHAWorkspaceDurableWithoutTrustOrLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := openTestStore(t)
		server, report, _ := readyTrust(t, s)
		op := workspaceFixture(server, 1)
		if err := s.BeginHAWorkspace(ctx, server, report, op); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
		ready := moveWorkspace(t, s, op, "ready", "verified")
		time.Sleep(72 * time.Hour)
		if got, err := s.HAWorkspace(ctx, op.ID); err != nil || got != ready {
			t.Fatal("workspace expired with a temporary claim")
		}
		requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
		if _, err := s.HAServerEnvelope(ctx, server); err != nil {
			t.Fatal("failed retirement lost the Server credential")
		}
		cleanup := moveWorkspace(t, s, ready, "removing", "")
		requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
		moveWorkspace(t, s, cleanup, "removed", "removed")
		if err := s.RetireHAServer(ctx, server.ID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestHAWorkspaceIdentityCASAndLiveEvidence(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	server, report, _ := readyTrust(t, s)
	op := workspaceFixture(server, 1)
	for _, change := range []func(*contracts.HAWorkspace){
		func(w *contracts.HAWorkspace) { w.ID = w.ServerID },
		func(w *contracts.HAWorkspace) { w.ManifestSHA256 = server.ConfigSHA256 },
		func(w *contracts.HAWorkspace) { w.State = "installing" },
		func(w *contracts.HAWorkspace) { w.Members[0].NodeID = w.Members[1].NodeID },
		func(w *contracts.HAWorkspace) { w.Members[1].State = "verified" },
		func(w *contracts.HAWorkspace) { w.Members[2].SHA256 = "malformed" },
	} {
		bad := op
		change(&bad)
		requireHAConflict(t, s.BeginHAWorkspace(ctx, server, report, bad))
	}
	stale := report
	stale.CheckedAt = time.Now().Add(-time.Minute)
	requireHAConflict(t, s.BeginHAWorkspace(ctx, server, stale, op))
	if err := s.BeginHAWorkspace(ctx, server, report, op); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"UPDATE ha_workspaces SET a_sha256=b_sha256",
		"DELETE FROM ha_workspaces",
		"UPDATE ha_workspaces SET state='removed',a_state='removed',b_state='removed',c_state='removed'",
		"UPDATE ha_servers SET state='retired',envelope_version=NULL,nonce=NULL,ciphertext=NULL",
	} {
		if _, err := s.DB().Exec(query); err == nil {
			t.Fatalf("unprotected change: %s", query)
		}
	}
	partial := op
	partial.Members[1].State = "verified"
	if err := s.UpdateHAWorkspace(ctx, op, partial); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, op, workspaceTransition(op, "ready", "verified")))
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, partial, op))
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, partial, workspaceTransition(partial, "ready", "")))
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, partial, workspaceTransition(partial, "installed", "verified")))
	bad := partial
	bad.Members[0].SHA256 = bad.Members[2].SHA256
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, partial, bad))
	if err := s.RevokeNode(ctx, "node-a", 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, partial, workspaceTransition(partial, "ready", "verified")))
	if got, err := s.HAWorkspace(ctx, op.ID); err != nil || got != partial {
		t.Fatal("failed finalization overwrote earlier progress")
	}
	cleanup := moveWorkspace(t, s, partial, "removing", "")
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, cleanup, workspaceTransition(cleanup, "removed", "")))
	moveWorkspace(t, s, cleanup, "removed", "removed")
	requireHAConflict(t, s.BeginHAWorkspace(ctx, server, report, workspaceFixture(server, 2)))
}

func TestHAWorkspaceConcurrentPreparation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "race.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	server, report, _ := readyTrust(t, s)
	// Race two SQLite connections against the same prepared Server.
	race := func(first, second func() error) (error, error) {
		start := make(chan struct{})
		a, b := make(chan error, 1), make(chan error, 1)
		go func() { <-start; a <- first() }()
		go func() { <-start; b <- second() }()
		close(start)
		return <-a, <-b
	}
	one, two := workspaceFixture(server, 1), workspaceFixture(server, 2)
	x, y := race(func() error { return s.BeginHAWorkspace(ctx, server, report, one) },
		func() error { return other.BeginHAWorkspace(ctx, server, report, two) })
	expected := one
	if x != nil {
		expected = two
		x, y = y, x
	}
	if x != nil || !errors.Is(y, ErrHAConflict) {
		t.Fatalf("competing claims: %v, %v", x, y)
	}
	if rows, err := s.HAWorkspaces(ctx); err != nil || len(rows) != 1 || rows[0] != expected {
		t.Fatal("winning claim lost")
	}
	cleanup := moveWorkspace(t, s, expected, "removing", "")
	moveWorkspace(t, other, cleanup, "removed", "removed")
	three := workspaceFixture(server, 3)
	x, y = race(func() error { return s.BeginHAWorkspace(ctx, server, report, three) },
		func() error { return other.RetireHAServer(ctx, server.ID) })
	if x == nil {
		requireHAConflict(t, y)
		if _, err := other.HAServerEnvelope(ctx, server); err != nil {
			t.Fatal("retirement erased credentials under the winning claim")
		}
	} else if !errors.Is(x, ErrNotFound) || y != nil {
		t.Fatalf("retirement race: %v, %v", x, y)
	}
}

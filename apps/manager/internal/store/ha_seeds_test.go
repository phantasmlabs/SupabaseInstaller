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

const dropSeeds = dropPrimaries + `DROP TABLE ha_data_purges; DELETE FROM schema_migrations WHERE version=52; DROP TRIGGER ha_seed_pin_workspace;
 DROP TABLE ha_seeds;
 DELETE FROM schema_migrations WHERE version=31;
`

func readySeed(t *testing.T, s *Store, d contracts.HADCS) (contracts.HASeed, contracts.HADCS) {
	t.Helper()
	if err := s.BeginHADCS(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	running := dcsTransition(d, "running", "started")
	if err := s.UpdateHADCS(t.Context(), d, running); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := contracts.HASeed{ID: fmt.Sprintf("%032x", 17001), ServerID: d.ServerID, DCSID: d.ID, WorkspaceID: d.WorkspaceID,
		ManifestSHA256: d.ManifestSHA256, State: "initializing", CreatedAt: now, UpdatedAt: now}
	return p, running
}

func TestHASeedUpgradeAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "seed.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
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
	d, trust, work := readyDCS(t, s)
	p, running := readySeed(t, s, d)
	if _, err := s.DB().Exec(dropSeeds); err != nil {
		t.Fatal(err)
	}
	restart()
	if _, err := s.HASeed(ctx, p.ServerID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unexpected seed after upgrade: %v", err)
	}
	if rows, err := s.HASeeds(ctx); err != nil || rows == nil || len(rows) != 0 {
		t.Fatal("unexpected initial list")
	}
	if err := s.BeginHASeed(ctx, p); err != nil {
		t.Fatal(err)
	}
	restart()
	if got, err := s.HASeed(ctx, p.ServerID); err != nil || got != p {
		t.Fatal("lost pending seed", err)
	}
	if _, err := s.HASeed(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("looked up by operation instead of server")
	}
	requireHAConflict(t, s.BeginHASeed(ctx, p))
	stopping := dcsTransition(running, "stopping", "")
	if err := s.UpdateHADCS(ctx, running, stopping); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")); err != nil {
		t.Fatal(err)
	}
	pinned := func() {
		t.Helper()
		requireHAConflict(t, s.UpdateHAWorkspace(ctx, work, workspaceTransition(work, "removing", "")))
		requireHAConflict(t, s.RetireHAServer(ctx, p.ServerID))
	}
	pinned()
	d.ID = fmt.Sprintf("%032x", 18001)
	d.CreatedAt, d.UpdatedAt = time.Now().UTC(), time.Now().UTC()
	second, running := readySeed(t, s, d)
	second.ID = fmt.Sprintf("%032x", 18002)
	requireHAConflict(t, s.BeginHASeed(ctx, second))
	stopping = dcsTransition(running, "stopping", "")
	if err := s.UpdateHADCS(ctx, running, stopping); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")); err != nil {
		t.Fatal(err)
	}
	moveTrust(t, s, moveTrust(t, s, trust, "removing", ""), "removed", "removed")
	done := p
	done.State, done.SystemID, done.UpdatedAt = "initialized", "18446744073709551615", time.Now().UTC()
	if err := s.CompleteHASeed(ctx, p, done); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.CompleteHASeed(ctx, p, done))
	restart()
	if list, err := s.HASeeds(ctx); err != nil || len(list) != 1 || list[0] != done {
		t.Fatalf("lost initialized seed: %v", err)
	}
	pinned()
	for _, query := range []string{"DELETE FROM ha_seeds", "UPDATE ha_seeds SET server_id=id", "UPDATE ha_seeds SET system_id='1'", "UPDATE ha_seeds SET state='initializing',system_id=''"} {
		if _, err := s.DB().Exec(query); err == nil {
			t.Fatalf("unprotected %s", query)
		}
	}
}

func TestHASeedRejectMismatchedOrStaleReceipts(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	d, _, _ := readyDCS(t, s)
	p, _ := readySeed(t, s, d)
	for _, mutate := range []func(*contracts.HASeed){
		func(x *contracts.HASeed) { x.ID = d.TrustID },
		func(x *contracts.HASeed) { x.ServerID = d.TrustID },
		func(x *contracts.HASeed) { x.WorkspaceID = d.TrustID },
		func(x *contracts.HASeed) { x.DCSID = d.TrustID },
		func(x *contracts.HASeed) { x.ManifestSHA256 = "bad" },
		func(x *contracts.HASeed) { x.CreatedAt = d.CreatedAt.Add(-1) },
		func(x *contracts.HASeed) { x.UpdatedAt = p.CreatedAt.Add(-1) },
		func(x *contracts.HASeed) { x.State = "initialized" },
		func(x *contracts.HASeed) { x.SystemID = "1" },
	} {
		bad := p
		mutate(&bad)
		requireHAConflict(t, s.BeginHASeed(ctx, bad))
	}
	if err := s.BeginHASeed(ctx, p); err != nil {
		t.Fatal(err)
	}
	done := p
	done.State, done.UpdatedAt = "initialized", time.Now().UTC()
	for _, id := range []string{"", "0", "-1", "00", "01", "1.0", "+1", " 1", "18446744073709551616"} {
		done.SystemID = id
		requireHAConflict(t, s.CompleteHASeed(ctx, p, done))
	}
	done.SystemID = "1234"
	stale := p
	stale.UpdatedAt = stale.UpdatedAt.Add(1)
	requireHAConflict(t, s.CompleteHASeed(ctx, stale, done))
	stale = done
	stale.WorkspaceID = d.ID
	requireHAConflict(t, s.CompleteHASeed(ctx, p, stale))
	if err := s.CompleteHASeed(ctx, p, done); err != nil {
		t.Fatal(err)
	}
}

func TestHASeedExpiredTrust(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openTestStore(t)
		d, trust, _ := readyDCS(t, s)
		p, _ := readySeed(t, s, d)
		time.Sleep(time.Until(trust.ExpiresAt.Add(-10 * time.Minute)))
		for _, m := range d.Members {
			if err := s.RecordNodeCapabilities(t.Context(), m.NodeID, 1, time.Now(), 2); err != nil {
				t.Fatal(err)
			}
		}
		p.CreatedAt, p.UpdatedAt = time.Now().UTC(), time.Now().UTC()
		requireHAConflict(t, s.BeginHASeed(t.Context(), p))
	})
}

func TestHASeedConcurrentInitialization(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "seed.db")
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
	d, _, _ := readyDCS(t, s)
	first, _ := readySeed(t, s, d)
	second := first
	second.ID = fmt.Sprintf("%032x", 18001)
	results := make(chan error, 2)
	go func() { results <- s.BeginHASeed(ctx, first) }()
	go func() { results <- other.BeginHASeed(ctx, second) }()
	oneWinner := func() {
		t.Helper()
		x, y := <-results, <-results
		if x == nil {
			x, y = y, x
		}
		if y != nil || !errors.Is(x, ErrHAConflict) {
			t.Fatalf("expected one winner: %v %v", x, y)
		}
	}
	oneWinner()
	p, err := s.HASeed(ctx, d.ServerID)
	if err != nil || p != first && p != second {
		t.Fatal("unexpected winner", err)
	}
	a := p
	a.State, a.SystemID, a.UpdatedAt = "initialized", "9", time.Now().UTC()
	b := a
	b.SystemID = "10"
	go func() { results <- s.CompleteHASeed(ctx, p, a) }()
	go func() { results <- other.CompleteHASeed(ctx, p, b) }()
	oneWinner()
	if got, err := s.HASeed(ctx, d.ServerID); err != nil || got != a && got != b {
		t.Fatal("lost receipt", err)
	}
}

func TestHASeedRequiresRunningCurrentMembers(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	d, _, _ := readyDCS(t, s)
	if err := s.BeginHADCS(ctx, d); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := contracts.HASeed{ID: fmt.Sprintf("%032x", 17002), ServerID: d.ServerID, DCSID: d.ID, WorkspaceID: d.WorkspaceID, ManifestSHA256: d.ManifestSHA256, State: "initializing", CreatedAt: now, UpdatedAt: now}
	requireHAConflict(t, s.BeginHASeed(ctx, p))
	running := dcsTransition(d, "running", "started")
	if err := s.UpdateHADCS(ctx, d, running); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeNode(ctx, "node-b", 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	p.CreatedAt, p.UpdatedAt = time.Now().UTC(), time.Now().UTC()
	requireHAConflict(t, s.BeginHASeed(ctx, p))
	if _, err := s.HASeed(ctx, p.ServerID); !errors.Is(err, ErrNotFound) {
		t.Fatal("refused seed persisted")
	}
}

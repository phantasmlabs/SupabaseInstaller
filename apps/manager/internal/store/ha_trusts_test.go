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

func readyTrust(t *testing.T, s *Store) (contracts.HAServer, contracts.HAPreflightReport, contracts.HATrust) {
	t.Helper()
	enrollHASeats(t, s)
	r := allocationLease(0)
	// Reserve spare application capacity on C so a run can use fewer replicas.
	for i, svc := range r.Plan.Services {
		if svc.Name == "postgrest" || svc.Name == "functions" {
			r.Plan.Services[i].Replicas[2] = 2
			r.Report.Services[i].Planned++
			r.Report.Services[i].Usable++
		}
	}
	server := readyServer(t, s, r, "managed", 1)
	if err := s.PrepareHAServer(t.Context(), server, r.Report, testServerEnvelope()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	op := contracts.HATrust{
		ID: fmt.Sprintf("%032x", 9001), ServerID: server.ID, ManifestSHA256: server.ManifestSHA256,
		State: "installing", CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Truncate(time.Second).Add(time.Hour),
	}
	for i, m := range server.Members {
		op.Members[i] = contracts.HATrustMember{Seat: m.Seat, NodeID: m.NodeID, State: "pending", SHA256: fmt.Sprintf("%064x", i+1)}
	}
	return server, r.Report, op
}

func trustTransition(op contracts.HATrust, state, memberState string) contracts.HATrust {
	op.State, op.UpdatedAt = state, time.Now().UTC()
	if memberState != "" {
		for i := range op.Members {
			op.Members[i].State = memberState
		}
	}
	return op
}

func moveTrust(t *testing.T, s *Store, before contracts.HATrust, state, memberState string) contracts.HATrust {
	t.Helper()
	after := trustTransition(before, state, memberState)
	if err := s.UpdateHATrust(t.Context(), before, after); err != nil {
		t.Fatalf("transition %s to %s: %v", before.State, state, err)
	}
	return after
}

func TestHATrustLifecycleAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "trust.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	server, report, op := readyTrust(t, s)
	if _, err = s.HATrust(ctx, op.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("unexpected operation before begin")
	}
	if err = s.BeginHATrust(ctx, server, report, op); err != nil {
		t.Fatal(err)
	}
	retry := op
	retry.ID = fmt.Sprintf("%032x", 9002)
	blocked := func() {
		t.Helper()
		requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
		requireHAConflict(t, s.BeginHATrust(ctx, server, report, retry))
		if _, err = s.HAServerEnvelope(ctx, server); err != nil {
			t.Fatalf("blocked retirement wiped credentials: %v", err)
		}
	}
	blocked()
	partial := op
	partial.Members[1].State = "verified"
	if err = s.UpdateHATrust(ctx, op, partial); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rows, err := s.HATrusts(ctx); err != nil || len(rows) != 1 || rows[0] != partial {
		t.Fatalf("lost partial operation: %v", err)
	}
	blocked()
	removing := moveTrust(t, s, partial, "removing", "")
	blocked()
	next := removing
	next.Members[2].State = "removed" // The last install reply could have been lost.
	if err = s.UpdateHATrust(ctx, removing, next); err != nil {
		t.Fatal(err)
	}
	blocked()
	removed := moveTrust(t, s, next, "removed", "removed")
	if rows, err := s.HATrusts(ctx); err != nil || len(rows) != 0 {
		t.Fatal("removed operation still active")
	}
	requireHAConflict(t, s.BeginHATrust(ctx, server, report, op))
	requireHAConflict(t, s.UpdateHATrust(ctx, removed, next))
	if err = s.BeginHATrust(ctx, server, report, retry); err != nil {
		t.Fatal(err)
	}
	verified := moveTrust(t, s, retry, "installing", "verified")
	installed := moveTrust(t, s, verified, "installed", "")
	blocked()
	removing = moveTrust(t, s, installed, "removing", "")
	moveTrust(t, s, removing, "removed", "removed")
	if err = s.RetireHAServer(ctx, server.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.ReleaseHAAllocation(ctx, server.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HATrust(ctx, op.ID); err != nil || got != removed {
		t.Fatalf("lost removed tombstone: %v", err)
	}
	retry.ID = fmt.Sprintf("%032x", 9003)
	if err := s.BeginHATrust(ctx, server, report, retry); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted retired server: %v", err)
	}
}

func TestHATrustInvalidIdentityAndTransitions(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	server, report, op := readyTrust(t, s)
	for _, change := range []func(*contracts.HATrust){
		func(a *contracts.HATrust) { a.ID = server.ID },
		func(a *contracts.HATrust) { a.ID = "invalid" },
		func(a *contracts.HATrust) { a.ServerID = a.ID },
		func(a *contracts.HATrust) { a.ManifestSHA256 = server.ConfigSHA256 },
		func(a *contracts.HATrust) { a.ExpiresAt = a.CreatedAt },
		func(a *contracts.HATrust) { a.ExpiresAt = a.ExpiresAt.Add(24 * time.Hour) },
		func(a *contracts.HATrust) { a.ExpiresAt = a.ExpiresAt.Add(time.Nanosecond) },
		func(a *contracts.HATrust) { a.Members[0].NodeID = a.Members[1].NodeID },
		func(a *contracts.HATrust) { a.Members[1].SHA256 = "invalid" },
		func(a *contracts.HATrust) { a.Members[2].Seat = "A" },
		func(a *contracts.HATrust) { a.Members[1].State = "verified" },
		func(a *contracts.HATrust) { a.State = "removing" },
	} {
		bad := op
		change(&bad)
		requireHAConflict(t, s.BeginHATrust(ctx, server, report, bad))
	}
	badServer := server
	badServer.Members[1].Generation++
	requireHAConflict(t, s.BeginHATrust(ctx, badServer, report, op))
	stale := report
	stale.CheckedAt = time.Now().Add(-time.Minute)
	requireHAConflict(t, s.BeginHATrust(ctx, server, stale, op))
	if err := s.BeginHATrust(ctx, server, report, op); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*contracts.HATrust){
		func(a *contracts.HATrust) { a.ID = fmt.Sprintf("%032x", 9003) },
		func(a *contracts.HATrust) { a.ManifestSHA256 = server.ConfigSHA256 },
		func(a *contracts.HATrust) { a.ExpiresAt = a.ExpiresAt.Add(time.Second) },
		func(a *contracts.HATrust) { a.UpdatedAt = a.CreatedAt.Add(-time.Second) },
		func(a *contracts.HATrust) { a.Members[1].SHA256 = a.Members[0].SHA256 },
		func(a *contracts.HATrust) { a.Members[0].Seat = "B" },
		func(a *contracts.HATrust) { a.Members[1].NodeID = "node-d" },
		func(a *contracts.HATrust) { a.Members[2].State = "removed" },
		func(a *contracts.HATrust) { a.State = "installed" },
		func(a *contracts.HATrust) { *a = trustTransition(*a, "removed", "removed") },
	} {
		bad := op
		change(&bad)
		requireHAConflict(t, s.UpdateHATrust(ctx, op, bad))
	}
	partial := op
	partial.Members[0].State = "verified"
	if err := s.UpdateHATrust(ctx, op, partial); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.UpdateHATrust(ctx, partial, op))
	requireHAConflict(t, s.UpdateHATrust(ctx, op, trustTransition(op, "installed", "verified")))
	removing := moveTrust(t, s, partial, "removing", "")
	requireHAConflict(t, s.UpdateHATrust(ctx, removing, trustTransition(removing, "removing", "verified")))
	requireHAConflict(t, s.UpdateHATrust(ctx, removing, trustTransition(removing, "removed", "")))
	requireHAConflict(t, s.UpdateHATrust(ctx, removing, trustTransition(removing, "installed", "verified")))
}

func TestHATrustExpiryStillRequiresCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openTestStore(t)
		ctx := t.Context()
		server, report, op := readyTrust(t, s)
		op.ExpiresAt = time.Now().UTC().Add(time.Second)
		if err := s.BeginHATrust(ctx, server, report, op); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		late := op
		late.Members[1].State = "verified"
		requireHAConflict(t, s.UpdateHATrust(ctx, op, late))
		requireHAConflict(t, s.UpdateHATrust(ctx, op, trustTransition(op, "installed", "verified")))
		requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
		if rows, err := s.HATrusts(ctx); err != nil || len(rows) != 1 || rows[0] != op {
			t.Fatal("expired operation vanished before cleanup")
		}
		removing := moveTrust(t, s, op, "removing", "")
		moveTrust(t, s, removing, "removed", "removed")
		if err := s.RetireHAServer(ctx, server.ID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestHATrustChecksCurrentEvidenceAtCommit(t *testing.T) {
	for _, change := range []string{"revoked", "expired sample", "lost claim"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				s := openTestStore(t)
				server, report, op := readyTrust(t, s)
				if err := s.BeginHATrust(ctx, server, report, op); err != nil {
					t.Fatal(err)
				}
				switch change {
				case "revoked":
					if err := s.RevokeNode(ctx, "node-a", 1, time.Now()); err != nil {
						t.Fatal(err)
					}
				case "expired sample":
					time.Sleep(haSampleLifetime)
					for _, m := range server.Members {
						if err := s.RecordNodeCapabilities(ctx, m.NodeID, 1, time.Now(), 2); err != nil {
							t.Fatal(err)
						}
					}
				case "lost claim":
					if _, err := s.DB().Exec("DELETE FROM ha_reserved_ports WHERE node_id='node-b'"); err != nil {
						t.Fatal(err)
					}
				}
				requireHAConflict(t, s.UpdateHATrust(ctx, op, trustTransition(op, "installed", "verified")))
				if got, err := s.HATrust(ctx, op.ID); err != nil || got != op {
					t.Fatal("failed finalization altered the receipt")
				}
				removing := moveTrust(t, s, op, "removing", "")
				moveTrust(t, s, removing, "removed", "removed")
				op.ID = fmt.Sprintf("%032x", 9002)
				requireHAConflict(t, s.BeginHATrust(ctx, server, report, op))
			})
		})
	}
}

func TestHATrustConcurrentWriters(t *testing.T) {
	for _, race := range []string{"second install", "retire", "equal timestamp"} {
		t.Run(race, func(t *testing.T) {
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
			server, report, op := readyTrust(t, s)
			first := func() error { return s.BeginHATrust(ctx, server, report, op) }
			var second func() error
			var one, two contracts.HATrust
			switch race {
			case "second install":
				two = op
				two.ID = fmt.Sprintf("%032x", 9002)
				second = func() error { return other.BeginHATrust(ctx, server, report, two) }
			case "retire":
				second = func() error { return other.RetireHAServer(ctx, server.ID) }
			case "equal timestamp":
				if err := first(); err != nil {
					t.Fatal(err)
				}
				one, two = op, op
				one.Members[0].State = "verified"
				two.Members[1].State = "verified"
				first = func() error { return s.UpdateHATrust(ctx, op, one) }
				second = func() error { return other.UpdateHATrust(ctx, op, two) }
			}
			start := make(chan struct{})
			a, b := make(chan error, 1), make(chan error, 1)
			go func() { <-start; a <- first() }()
			go func() { <-start; b <- second() }()
			close(start)
			x, y := <-a, <-b
			if race == "retire" && y == nil {
				if !errors.Is(x, ErrNotFound) {
					t.Fatalf("install admitted after retirement: %v", x)
				}
				if rows, err := s.HATrusts(ctx); err != nil || len(rows) != 0 {
					t.Fatal("operation left after retirement")
				}
				return
			}
			if !((x == nil && errors.Is(y, ErrHAConflict)) || (y == nil && errors.Is(x, ErrHAConflict))) {
				t.Fatalf("expected one successful change, got %v and %v", x, y)
			}
			expected := op
			if y == nil {
				expected = two
			} else if race == "equal timestamp" {
				expected = one
			}
			if rows, err := s.HATrusts(ctx); err != nil || len(rows) != 1 || rows[0] != expected {
				t.Fatalf("winner lost or overwritten: %v", err)
			}
			if _, err := other.HAServerEnvelope(ctx, server); err != nil {
				t.Fatal("operation and retirement both committed")
			}
		})
	}
}

func TestHATrustUpgradeAndIdentityGuards(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	server, report, op := readyTrust(t, s)
	// Simulate an existing 027 database with an allocated, prepared Server.
	if _, err := s.DB().Exec(dropDCS + `DROP TRIGGER ha_workspace_before_server_retirement;
 DROP TABLE ha_workspaces;
 DROP TRIGGER ha_trust_before_server_retirement;
 DROP TABLE ha_trusts;
 DELETE FROM schema_migrations WHERE version IN (28,29)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.HAServerEnvelope(ctx, server); err != nil {
		t.Fatal("upgrade lost prepared server")
	}
	if err := s.BeginHATrust(ctx, server, report, op); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"UPDATE ha_trusts SET a_sha256=b_sha256",
		"UPDATE ha_trusts SET expires_at_ns=expires_at_ns+1000000000",
		"UPDATE ha_trusts SET fresh_report_json='{}'",
		"UPDATE ha_trusts SET state='removed',a_state='removed',b_state='removed',c_state='removed'",
		"DELETE FROM ha_trusts",
		"UPDATE ha_servers SET state='retired',envelope_version=NULL,nonce=NULL,ciphertext=NULL",
	} {
		if _, err := s.DB().Exec(query); err == nil {
			t.Fatalf("unprotected change: %s", query)
		}
	}
	if _, err := s.DB().Exec(`DROP TRIGGER ha_server_identity_immutable;
 UPDATE ha_servers SET manifest_json=json_set(manifest_json,'$.members[0].nodeId','different')`); err != nil {
		t.Fatal(err)
	}
	got, err := s.HATrust(ctx, op.ID)
	requireHAConflict(t, err)
	if got != (contracts.HATrust{}) {
		t.Fatal("returned a partially validated recipient")
	}
	_, err = s.HATrusts(ctx)
	requireHAConflict(t, err)
	requireHAConflict(t, s.UpdateHATrust(ctx, op, trustTransition(op, "removing", "")))
}

package store

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

func testServerEnvelope() secrets.Envelope {
	var nonce [12]byte
	rand.Read(nonce[:])
	return secrets.Envelope{Version: 1, Nonce: nonce[:], Ciphertext: []byte("fixture-sealed-credential")}
}

func readyServer(t *testing.T, s *Store, r contracts.HAReservation, slug string, attempt int) contracts.HAServer {
	t.Helper()
	ctx := t.Context()
	_, stage, a := stageAllocation(t, s, r, attempt)
	if err := s.AllocateHA(ctx, r, stage, a); err != nil {
		t.Fatal(err)
	}
	cleanup, _, err := s.HAStage(ctx, a.StageID)
	if err != nil {
		t.Fatal(err)
	}
	moveStage(t, s, cleanup, "discarded", "discarded")
	server, err := habootstrap.NewServer(a, slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func TestHAServerLifecycleAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "server.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r, stage, a := readyAllocation(t, s)
	if err = s.AllocateHA(ctx, r, stage, a); err != nil {
		t.Fatal(err)
	}
	server, err := habootstrap.NewServer(a, "bee", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HAServer(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("unexpected server")
	}
	if err := s.RetireHAServer(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("retired missing server")
	}
	if err := s.CheckHAServer(ctx, server, r.Report); !errors.Is(err, ErrNotFound) {
		t.Fatal("verified missing server")
	}
	requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
	cleanup, _, err := s.HAStage(ctx, stage.ID)
	if err != nil {
		t.Fatal(err)
	}
	moveStage(t, s, cleanup, "discarded", "discarded")
	if err = s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
	requireHAConflict(t, s.ReleaseHAAllocation(ctx, a.ID))
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	saved, err := s.HAServer(ctx, a.ID)
	if err != nil || !reflect.DeepEqual(saved, server) {
		t.Fatalf("manifest changed after restart: %v", err)
	}
	if rows, err := s.HAServers(ctx); err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], server) {
		t.Fatal("missing prepared server")
	}
	if err := s.CheckHAServer(ctx, saved, r.Report); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB().QueryRow("SELECT (SELECT COUNT(*) FROM projects)+(SELECT COUNT(*) FROM operations)").Scan(&count); err != nil || count != 0 {
		t.Fatal("preparation created runtime work")
	}
	for range 2 {
		if err := s.RetireHAServer(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
	}
	if rows, err := s.HAServers(ctx); err != nil || len(rows) != 1 || rows[0].State != "retired" {
		t.Fatal("retired server awaiting release was hidden")
	}
	if err := s.CheckHAServer(ctx, saved, r.Report); !errors.Is(err, ErrNotFound) {
		t.Fatal("retired manifest still live")
	}
	requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
	if err := s.CreateProject(ctx, projectFixture(), configurationFixture()); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatal("reclaimed slug before release")
	}
	if err := s.ReleaseHAAllocation(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.HAServers(ctx); err != nil || len(rows) != 0 {
		t.Fatal("released server in active list")
	}
	if old, err := s.HAServer(ctx, a.ID); err != nil || old.State != "retired" || old.ManifestSHA256 != server.ManifestSHA256 {
		t.Fatal("retired tombstone lost")
	}
	if err := s.RetireHAServer(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
	cfg := configurationFixture()
	cfg.General.Domain = r.Plan.Ingress.HTTPHost
	if err := s.CreateProject(ctx, projectFixture(), cfg); err != nil {
		t.Fatalf("released names not reusable: %v", err)
	}
}

func TestHAServerRespectsProjectNamesAndPendingDomain(t *testing.T) {
	for _, tc := range []string{"slug", "domain", "pending"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			enrollHASeats(t, s)
			r := allocationLease(0)
			server := readyServer(t, s, r, "managed", 1)
			p, cfg := projectFixture(), configurationFixture()
			p.Deployment = contracts.LocalDeployment()
			p.Deployment.NodeID = "node-b"
			domain := strings.ToUpper(r.Plan.Ingress.HTTPHost) + "."
			if tc == "slug" {
				p.Slug = server.Slug
			}
			if tc == "domain" {
				cfg.General.Domain = domain
			}
			if err := s.CreateProject(ctx, p, cfg); err != nil {
				t.Fatal(err)
			}
			if tc == "pending" {
				cfg.General.Domain = domain
				if _, _, err := s.AdmitConfiguration(ctx, nodeAdmission(p, cfg)); err != nil {
					t.Fatal(err)
				}
			}
			requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
			if _, err := s.HAServer(ctx, server.ID); !errors.Is(err, ErrNotFound) {
				t.Fatal("partial identity persisted")
			}
			if err := s.CheckHAAllocation(ctx, r.ID, r.Report); err != nil {
				t.Fatal("failed preparation damaged allocation")
			}
		})
	}
}

func TestHAServerBlocksStandaloneCreationAndDomainPublication(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	enrollHASeats(t, s)
	p, cfg := createNodeProject(t, s, "other", "node-c")
	r := allocationLease(0)
	server := readyServer(t, s, r, "bee", 1)
	if err := s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(ctx, projectFixture(), configurationFixture()); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("duplicate slug: %v", err)
	}
	candidate := projectFixture()
	candidate.Slug = "new"
	cfg.General.Domain = strings.ToUpper(r.Plan.Ingress.HTTPHost) + "."
	if err := s.CreateProject(ctx, candidate, cfg); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("duplicate HTTP host: %v", err)
	}
	if _, _, err := s.AdmitConfiguration(ctx, nodeAdmission(p, cfg)); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("candidate took HA domain: %v", err)
	}
	if err := s.PersistAllocatedConfiguration(ctx, p.ID, cfg, time.Now()); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("configuration publication took HA domain: %v", err)
	}
	// Emulate an old canonical candidate being republished after an upgrade.
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB().Exec(`UPDATE project_configuration SET config_json=? WHERE project_id=?`, string(raw), p.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitCanonicalConfiguration(ctx, p.ID, time.Now()); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("canonical publication took HA domain: %v", err)
	}
	saved, err := s.GetProject(ctx, p.ID)
	if err != nil || saved.Domain != "other.example.com" {
		t.Fatalf("published protected domain: %v", err)
	}
}

func TestHAServerNamesExclusiveAcrossAllocations(t *testing.T) {
	for _, test := range []string{"slug", "domain", "empty-domain"} {
		t.Run(test, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			enrollHASeats(t, s)
			r, r2 := allocationLease(0), allocationLease(10)
			otherSlug := "second"
			switch test {
			case "slug":
				r2.Plan.Ingress.HTTPHost = "new.example.com"
				otherSlug = "first"
			case "domain":
				r2.Plan.Ingress.HTTPHost = strings.ToUpper(r.Plan.Ingress.HTTPHost)
			case "empty-domain":
				r.Plan.Ingress.HTTPHost = ""
				r2.Plan.Ingress.HTTPHost = ""
			}
			first := readyServer(t, s, r, "first", 1)
			second := readyServer(t, s, r2, otherSlug, 2)
			if err := s.PrepareHAServer(ctx, first, r.Report, testServerEnvelope()); err != nil {
				t.Fatal(err)
			}
			if test != "empty-domain" {
				requireHAConflict(t, s.PrepareHAServer(ctx, second, r2.Report, testServerEnvelope()))
				if err := s.RetireHAServer(ctx, first.ID); err != nil {
					t.Fatal(err)
				}
				requireHAConflict(t, s.PrepareHAServer(ctx, second, r2.Report, testServerEnvelope()))
				if err := s.ReleaseHAAllocation(ctx, first.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.PrepareHAServer(ctx, second, r2.Report, testServerEnvelope()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHAServerRequiresLiveChecksAfterLeaseExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := openTestStore(t)
		enrollHASeats(t, s)
		r := allocationLease(0)
		server := readyServer(t, s, r, "managed", 1)
		time.Sleep(contracts.HAPrepareTTL)
		fresh := allocationLease(0).Report
		requireHAConflict(t, s.PrepareHAServer(ctx, server, fresh, testServerEnvelope()))
		for _, member := range r.Plan.Members {
			if err := s.RecordNodeCapabilities(ctx, member.NodeID, 1, time.Now().UTC(), 2); err != nil {
				t.Fatal(err)
			}
		}
		requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
		bad := server
		bad.Generation++
		requireHAConflict(t, s.PrepareHAServer(ctx, bad, fresh, testServerEnvelope()))
		bad = server
		bad.Slug = "another"
		requireHAConflict(t, s.PrepareHAServer(ctx, bad, fresh, testServerEnvelope()))
		if err := s.PrepareHAServer(ctx, server, fresh, testServerEnvelope()); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckHAServer(ctx, server, fresh); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.CheckHAServer(ctx, bad, fresh))
		requireHAConflict(t, s.CheckHAServer(ctx, server, r.Report))
		low := allocationLease(0).Report
		low.Members[2].Resources.CPUPercent = 99
		requireHAConflict(t, s.CheckHAServer(ctx, server, low))
		if err := s.RevokeNode(ctx, "node-a", 1, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, s.CheckHAServer(ctx, server, fresh))
		requireHAConflict(t, s.ReleaseHAAllocation(ctx, server.ID))
		if err := s.RetireHAServer(ctx, server.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.ReleaseHAAllocation(ctx, server.ID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestHAServerPreparationRacesOtherAdmissions(t *testing.T) {
	for _, operation := range []string{"create", "pending", "release", "duplicate"} {
		t.Run(operation, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "concurrent.db")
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
			enrollHASeats(t, s)
			r := allocationLease(0)
			server := readyServer(t, s, r, "bee", 1)
			firstKeys, secondKeys := testServerEnvelope(), testServerEnvelope()
			var competing func() error
			otherConflict := ErrHAConflict
			switch operation {
			case "create":
				competing = func() error { return other.CreateProject(ctx, projectFixture(), configurationFixture()) }
				otherConflict = ErrConfigurationConflict
			case "pending":
				p, cfg := createNodeProject(t, s, "other", "node-a")
				cfg.General.Domain = r.Plan.Ingress.HTTPHost
				competing = func() error { _, _, err := other.AdmitConfiguration(ctx, nodeAdmission(p, cfg)); return err }
				otherConflict = ErrConfigurationConflict
			case "release":
				competing = func() error { return other.ReleaseHAAllocation(ctx, server.ID) }
			case "duplicate":
				competing = func() error { return other.PrepareHAServer(ctx, server, r.Report, secondKeys) }
			}
			start := make(chan struct{})
			prepared, raced := make(chan error, 1), make(chan error, 1)
			go func() { <-start; prepared <- s.PrepareHAServer(ctx, server, r.Report, firstKeys) }()
			go func() { <-start; raced <- competing() }()
			close(start)
			one, two := <-prepared, <-raced
			if !((one == nil && errors.Is(two, otherConflict)) || (two == nil && errors.Is(one, ErrHAConflict))) {
				t.Fatalf("want exactly one admission, got prepare=%v %s=%v", one, operation, two)
			}
			if one == nil || operation == "duplicate" {
				if err := other.CheckHAServer(ctx, server, r.Report); err != nil {
					t.Fatalf("lost prepared identity: %v", err)
				}
				expected := firstKeys
				if one != nil {
					expected = secondKeys
				}
				if keys, err := s.HAServerEnvelope(ctx, server); err != nil || !reflect.DeepEqual(keys, expected) {
					t.Fatal("losing request changed the credentials")
				}
			} else if _, err := s.HAServer(ctx, server.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("losing manifest persisted: %v", err)
			}
		})
	}
}

func TestHAServerCorruptionFencesReleaseAndRebinding(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	enrollHASeats(t, s)
	r := allocationLease(0)
	server := readyServer(t, s, r, "bee", 1)
	if err := s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"UPDATE ha_servers SET manifest_json='{}'",
		"UPDATE ha_servers SET slug='another'",
		"UPDATE ha_servers SET active_id=NULL",
		"DELETE FROM ha_servers",
		"UPDATE ha_allocations SET state='released',active_reservation_id=NULL",
	} {
		if _, err := s.DB().Exec(sql); err == nil {
			t.Fatalf("unprotected server: %s", sql)
		}
	}
	if _, err := s.DB().Exec(`DROP TRIGGER ha_server_identity_immutable;
 UPDATE ha_servers SET manifest_json=json_set(manifest_json,'$.members[0].ports.writer',9000)`); err != nil {
		t.Fatal(err)
	}
	_, err := s.HAServer(ctx, server.ID)
	requireHAConflict(t, err)
	_, err = s.HAServers(ctx)
	requireHAConflict(t, err)
	requireHAConflict(t, s.CheckHAServer(ctx, server, r.Report))
	requireHAConflict(t, s.RetireHAServer(ctx, server.ID))
	requireHAConflict(t, s.ReleaseHAAllocation(ctx, server.ID))
	if err := s.CreateProject(ctx, projectFixture(), configurationFixture()); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatal("damaged record lost name reservation")
	}
	if used, err := s.PortInUseOnNode(ctx, "node-b", 8103); err != nil || !used {
		t.Fatal("damaged record released ports")
	}
}

func TestHAServerUpgradeWithExistingAllocation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	enrollHASeats(t, s)
	r := allocationLease(0)
	server := readyServer(t, s, r, "managed", 1)
	// Preserve the 026 allocation and its cleanup evidence across the upgrade.
	if _, err := s.DB().Exec(dropDCS + `DROP TABLE ha_workspaces;
 DROP TABLE ha_trusts;
 DROP TRIGGER ha_server_before_allocation_release;
 DROP TABLE ha_servers;
 DELETE FROM schema_migrations WHERE version IN (27,28,29)`); err != nil {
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
	if rows, err := s.HAServers(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("unexpected migration side effects: %v", err)
	}
	if err := s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()); err != nil {
		t.Fatal(err)
	}
}

package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func seedDeploymentPortStore(t *testing.T, path string) *sql.DB {
	t.Helper()
	legacy := seedPreDeploymentStore(t, path)
	script, err := migrationFiles.ReadFile("migrations/017_project_deployments.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(string(script) + `
INSERT INTO schema_migrations VALUES (17, '2026-09-03T00:00:00Z');
UPDATE project_deployments SET node_id='node-a', generation=5 WHERE project_id='p';
INSERT INTO configuration_reservations VALUES ('domain','pending.example.com','p','op',7,'2026-09-02T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	return legacy
}

func TestNodePortMigrationPreservesDeploymentAndReservations(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	legacy := seedDeploymentPortStore(t, path)
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, port := range []int{8010, 8011} {
			if used, err := s.PortInUseOnNode(ctx, "node-a", port); err != nil || !used {
				t.Fatalf("lost port %d after migration: %v", port, err)
			}
			if used, err := s.PortInUse(ctx, port); err != nil || used {
				t.Fatalf("port %d leaked to local: used=%v, err=%v", port, used, err)
			}
		}
		var allocations, reservations int
		if err := s.DB().QueryRow(`SELECT count(*) FROM port_allocations WHERE project_id='p' AND node_id='node-a' AND kind='API' AND port=8010 AND created_at='2026-09-01T00:00:00Z'`).Scan(&allocations); err != nil || allocations != 1 {
			t.Fatalf("legacy allocations = %d, %v", allocations, err)
		}
		if err := s.DB().QueryRow(`SELECT count(*) FROM configuration_reservations WHERE project_id='p' AND node_id='node-a' AND generation=5 AND operation_id='op' AND revision=7 AND created_at='2026-09-02T00:00:00Z'`).Scan(&reservations); err != nil || reservations != 2 {
			t.Fatalf("legacy reservations = %d, %v", reservations, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNodePortMigrationRejectsUnroutableOwnersAtomically(t *testing.T) {
	for _, corrupt := range []string{
		`DELETE FROM project_deployments`,
		`DELETE FROM port_allocations; UPDATE project_deployments SET node_id=' '`,
		`UPDATE project_deployments SET generation='invalid'`,
	} {
		t.Run(corrupt, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "manager.db")
			legacy := seedDeploymentPortStore(t, path)
			if _, err := legacy.Exec(corrupt); err != nil {
				t.Fatal(err)
			}
			if s, err := Open(path); err == nil {
				_ = s.Close()
				t.Fatal("migrated unroutable reservations")
			}
			var applied, rows int
			if err := legacy.QueryRow(`SELECT (SELECT count(*) FROM schema_migrations WHERE version=18), (SELECT count(*) FROM configuration_reservations)`).Scan(&applied, &rows); err != nil || applied != 0 || rows != 2 {
				t.Fatalf("partial migration: applied=%d rows=%d err=%v", applied, rows, err)
			}
			if _, err := legacy.Exec(`INSERT INTO port_allocations VALUES(8001,'p','STUDIO','2026-09-03T00:00:00Z')`); err != nil {
				t.Fatalf("legacy allocation table was not restored: %v", err)
			}
		})
	}
}

func createNodeProject(t *testing.T, s *Store, id, node string) (contracts.Project, contracts.ProjectConfiguration) {
	t.Helper()
	p, cfg := projectFixture(), configurationFixture()
	p.ID, p.Name, p.Slug = id, id, id
	p.Deployment = contracts.LocalDeployment()
	p.Deployment.NodeID = node
	cfg.General.Domain = id + ".example.com"
	if err := s.CreateProject(t.Context(), p, cfg); err != nil {
		t.Fatal(err)
	}
	return p, cfg
}

func nodeAdmission(p contracts.Project, cfg contracts.ProjectConfiguration) ConfigurationAdmission {
	id := "update-" + p.ID
	now := time.Now().UTC()
	op := contracts.Operation{ID: id, ProjectID: p.ID, Type: contracts.OperationUpdateConfig, Status: contracts.OperationQueued, CreatedAt: now}
	return ConfigurationAdmission{Operation: op, ProjectID: p.ID, Owner: id, ExpectedRevision: 1, ExpectedDeployment: p.Deployment, Configuration: cfg, Now: now}
}

func TestNodeScopedAdmissionAndPublicationKeepDomainsGlobal(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	a, cfgA := createNodeProject(t, s, "alpha", "node-a")
	b, cfgB := createNodeProject(t, s, "beta", "node-b")
	c, cfgC := createNodeProject(t, s, "gamma", "node-a")
	cfgA.Network.APIPort = 8100
	cfgA.General.Domain = "pending.example.com"
	if _, _, err := s.AdmitConfiguration(ctx, nodeAdmission(a, cfgA)); err != nil {
		t.Fatal(err)
	}
	cfgC.Network.StudioPort = 8100
	if _, _, err := s.AdmitConfiguration(ctx, nodeAdmission(c, cfgC)); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("same-node admission with another service = %v", err)
	}
	cfgB.Network.APIPort = 8100
	probe := nodeAdmission(b, cfgB)
	probe.Configuration.General.Domain = cfgA.General.Domain
	if _, _, err := s.AdmitConfiguration(ctx, probe); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("cross-node candidate domain = %v", err)
	}
	newProject := projectFixture()
	if err := s.CreateProject(ctx, newProject, cfgA); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("new project stole pending domain: %v", err)
	}
	if _, _, err := s.AdmitConfiguration(ctx, nodeAdmission(b, cfgB)); err != nil {
		t.Fatalf("independent port on second node: %v", err)
	}
	for _, p := range []contracts.Project{a, b} {
		if err := s.CommitCanonicalConfiguration(ctx, p.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
		if port, err := s.ReservedPort(ctx, p.ID, "API"); err != nil || port != 8100 {
			t.Fatalf("published %s API = %d, %v", p.ID, port, err)
		}
	}
	if _, _, err := s.AdmitConfiguration(ctx, nodeAdmission(c, cfgC)); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("same-node committed port = %v", err)
	}
	if _, err := admitStoreConfiguration(s, a.ID, 2, configurationFixture(), "implicit"); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("implicit edit could replace remote port claims: %v", err)
	}
	if err := s.CreateProject(ctx, newProject, cfgA); err == nil {
		t.Fatal("new project stole committed domain")
	}
	newProject.Slug = a.Slug
	if err := s.CreateProject(ctx, newProject, configurationFixture()); err == nil {
		t.Fatal("two nodes shared the same project slug")
	}
	if err := s.DeleteProject(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if used, err := s.PortInUseOnNode(ctx, "node-a", 8100); err != nil || used {
		t.Fatalf("deleted project's port still in use: %v, %v", used, err)
	}
	if used, err := s.PortInUseOnNode(ctx, "node-b", 8100); err != nil || !used {
		t.Fatalf("other node's port was freed: %v, %v", used, err)
	}
}

func TestAdmissionRejectsUnexpectedDeploymentAndStalePublication(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	p, cfg := createNodeProject(t, s, "one", "node-a")
	input := nodeAdmission(p, cfg)
	input.ExpectedDeployment = contracts.LocalDeployment()
	if _, _, err := s.AdmitConfiguration(ctx, input); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("explicit wrong target without ports: %v", err)
	}
	input.ExpectedDeployment = contracts.ProjectDeployment{}
	input.Configuration.Network.APIPort = 8100
	if _, _, err := s.AdmitConfiguration(ctx, input); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("implicit remote port: %v", err)
	}
	input.ExpectedDeployment = p.Deployment
	if _, _, err := s.AdmitConfiguration(ctx, input); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE project_deployments SET generation=2 WHERE project_id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitCanonicalConfiguration(ctx, p.ID, time.Now()); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("published reservation for previous generation: %v", err)
	}
	if used, err := s.PortInUseOnNode(ctx, "node-a", 8100); err != nil || !used {
		t.Fatalf("stale publish lost pending port: %v, %v", used, err)
	}
	if _, err := s.DB().Exec(`DELETE FROM project_deployments WHERE project_id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReservedPort(ctx, p.ID, "API"); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("missing deployment treated as unallocated: %v", err)
	}
	if _, err := s.TryReservePorts(ctx, p.ID, map[string]int{"API": 8101}, time.Now()); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("reserve with missing mapping: %v", err)
	}
	if err := s.ReleaseProjectPorts(ctx, p.ID); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("release with missing mapping: %v", err)
	}
}

func TestNodePortPublicationFailureKeepsClaimsUntilOwnedRollback(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	p, cfg := createNodeProject(t, s, "one", "node-a")
	other, otherCfg := createNodeProject(t, s, "two", "node-b")
	cfg.Network.APIPort, otherCfg.Network.APIPort = 8110, 8111
	if err := s.PersistAllocatedConfiguration(ctx, p.ID, cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.PersistAllocatedConfiguration(ctx, other.ID, otherCfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg.Network.APIPort = 8111
	input := nodeAdmission(p, cfg)
	candidate, lease, err := s.AdmitConfiguration(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	startStoredOperation(t, s, input.Owner, input.Now)
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_port BEFORE INSERT ON port_allocations
WHEN NEW.project_id='one' AND NEW.port=8111 BEGIN SELECT RAISE(ABORT, 'projection failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkConfigurationGoodOwned(ctx, p.ID, candidate.Revision, input.Owner, lease.Fence, "COMMITTED", time.Now()); err == nil {
		t.Fatal("publication succeeded despite failed port write")
	}
	if applied, err := s.GetConfiguration(ctx, p.ID); err != nil || applied.LastGoodRevision != 1 {
		t.Fatalf("published failed revision: %d, %v", applied.LastGoodRevision, err)
	}
	if port, err := s.ReservedPort(ctx, p.ID, "API"); err != nil || port != 8110 {
		t.Fatalf("lost last good claim: %d, %v", port, err)
	}
	if used, err := s.PortInUseOnNode(ctx, "node-a", 8111); err != nil || !used {
		t.Fatalf("released pending claim before rollback: %v, %v", used, err)
	}
	if err := s.RestoreConfigurationStateOwned(ctx, p.ID, candidate.Revision, input.Owner, lease.Fence, time.Now()); err != nil {
		t.Fatal(err)
	}
	if used, err := s.PortInUseOnNode(ctx, "node-a", 8111); err != nil || used {
		t.Fatalf("retained claim after rollback: %v, %v", used, err)
	}
	if port, err := s.ReservedPort(ctx, other.ID, "API"); err != nil || port != 8111 {
		t.Fatalf("other node affected by rollback: %d, %v", port, err)
	}
}

func TestCanonicalPublicationPreservesLegacyAPIPortAndPoolerAlias(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	p, cfg := createNodeProject(t, s, "one", "local")
	if reserved, err := s.TryReservePorts(ctx, p.ID, map[string]int{"API": 8110}, time.Now()); err != nil || !reserved {
		t.Fatalf("seed API claim: %v, %v", reserved, err)
	}
	// Legacy configurations can omit the API port, in which case Manager
	// reconciles using the existing committed binding.
	cfg.Services.Supavisor = true
	cfg.Network.PoolerPort, cfg.Pooler.TransactionPort, cfg.Pooler.SessionPort = 8111, 8111, 8112
	if _, _, err := s.AdmitConfiguration(ctx, nodeAdmission(p, cfg)); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitCanonicalConfiguration(ctx, p.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]int{"API": 8110, "POOLER_TRANSACTION": 8111, "POOLER_SESSION": 8112} {
		if port, err := s.ReservedPort(ctx, p.ID, kind); err != nil || port != want {
			t.Fatalf("%s port = %d, %v, want %d", kind, port, err, want)
		}
	}
}

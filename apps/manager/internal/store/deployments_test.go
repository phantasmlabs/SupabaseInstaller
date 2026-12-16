package store

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

// seedPreDeploymentStore creates a database from the historical migrations
// so upgrade fixtures never depend on today's schema or create path.
func seedPreDeploymentStore(t *testing.T, path string) *sql.DB {
	t.Helper()
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	files, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.Name() >= "017_" {
			break
		}
		script, err := migrationFiles.ReadFile("migrations/" + file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(`INSERT OR IGNORE INTO schema_migrations VALUES (?, '2026-09-01T00:00:00Z')`, file.Name()[:3]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.Exec(`
INSERT INTO projects(id,name,slug,domain,site_url,status,health,supabase_version,preset,services_json,config_revision,last_good_revision,created_at,updated_at)
VALUES ('p','Bee','bee','bee.example.com','https://example.com','RUNNING','HEALTHY','self-hosted/v0.8.0','STANDARD','{"database":true}',7,6,'2026-09-01T00:00:00Z','2026-09-02T00:00:00Z');
INSERT INTO project_configuration VALUES ('p', ?, '2026-09-02T00:00:00Z');
INSERT INTO project_secrets VALUES ('p','jwt',1,x'0102',x'03ff','2026-09-01T00:00:00Z');
INSERT INTO port_allocations VALUES (8010,'p','API','2026-09-01T00:00:00Z');
INSERT INTO operations(id,project_id,type,status,current_step,progress,created_at)
VALUES ('op','p','UPDATE_CONFIG','RUNNING','reconcile',45,'2026-09-02T00:00:00Z');
INSERT INTO configuration_reservations VALUES ('port:8011','8011','p','op',7,'2026-09-02T00:00:00Z');`, legacyDeploymentConfig); err != nil {
		t.Fatal(err)
	}
	return legacy
}

const legacyDeploymentConfig = `{"general":{"domain":"pending.example.com"},"network":{"apiPort":8011}}`

func TestDeploymentMigrationPreservesLegacyServer(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	legacy := seedPreDeploymentStore(t, path)
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.GetProject(ctx, "p")
	if err != nil || p.Deployment != contracts.LocalDeployment() || p.Slug != "bee" || p.Domain != "bee.example.com" || p.Health != contracts.HealthHealthy || p.ConfigurationRevision != 7 {
		t.Fatalf("upgraded project = %+v, %v", p, err)
	}
	var raw string
	var applied int
	if err := s.DB().QueryRow(`SELECT c.config_json, p.last_good_revision FROM projects p JOIN project_configuration c ON c.project_id=p.id WHERE p.id='p'`).Scan(&raw, &applied); err != nil || raw != legacyDeploymentConfig || applied != 6 {
		t.Fatalf("canonical configuration or applied revision changed: %v", err)
	}
	if secret, err := s.GetSecret(ctx, "p", "jwt"); err != nil || secret.Version != 1 || !bytes.Equal(secret.Nonce, []byte{1, 2}) || !bytes.Equal(secret.Ciphertext, []byte{3, 255}) {
		t.Fatalf("secret envelope changed: %v", err)
	}
	if port, err := s.ReservedPort(ctx, "p", "API"); err != nil || port != 8010 {
		t.Fatalf("committed port = %d, %v", port, err)
	}
	if reserved, err := s.PortInUse(ctx, 8011); err != nil || !reserved {
		t.Fatalf("lost pending port: %v", err)
	}
	if op, err := s.GetOperation(ctx, "op"); err != nil || op.ProjectID != "p" || op.Status != contracts.OperationRunning || op.CurrentStep != "reconcile" || op.Progress != 45 {
		t.Fatalf("in-flight operation = %+v, %v", op, err)
	}
	// Retain the stored topology, even when it cannot currently be dispatched.
	other := projectFixture()
	other.Deployment = contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: "node-a", Generation: 9}
	other.Slug = "other"
	cfg := configurationFixture()
	cfg.General.Domain = "other.example.com"
	if err := s.CreateProject(ctx, other, cfg); err != nil {
		t.Fatal(err)
	}
	// A later restart must never repair a lost mapping by targeting this host.
	if _, err := s.DB().Exec(`DELETE FROM project_deployments WHERE project_id='p'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.GetProjectDeployment(ctx, "p"); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("missing deployment after reopen: %v", err)
	}
	if got, err := reopened.GetProjectDeployment(ctx, other.ID); err != nil || got != other.Deployment {
		t.Fatalf("reopened deployment = %+v, %v", got, err)
	}
}

func TestDeploymentCreateIsAtomic(t *testing.T) {
	s := openTestStore(t)
	p := projectFixture()
	// Simulate failure of the mapping write, after the project insert.
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_mapping BEFORE INSERT ON project_deployments BEGIN SELECT RAISE(ABORT, 'mapping failed'); END`); err != nil {
		t.Fatal(err)
	}
	mutations := []SecretMutation{{Kind: "jwt", Envelope: secrets.Envelope{Version: 1, Nonce: []byte{1}, Ciphertext: []byte{2}}}}
	if err := s.CreateProjectWithSecrets(t.Context(), p, configurationFixture(), mutations); err == nil {
		t.Fatal("created a server without a deployment")
	}
	for _, table := range []string{"projects", "project_deployments", "project_configuration", "project_secrets"} {
		var count int
		if err := s.DB().QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s rows after failure = %d, %v", table, count, err)
		}
	}
}

func TestDeploymentSurvivesConfigurationAndFollowsProjectDeletion(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	p, cfg := projectFixture(), configurationFixture()
	p.Deployment = contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: "node-a", Generation: 5}
	if err := s.CreateProject(ctx, p, cfg); err != nil {
		t.Fatal(err)
	}
	cfg.General.Domain = "new.example.com"
	if _, err := admitStoreConfiguration(s, p.ID, 1, cfg, "op"); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitCanonicalConfiguration(ctx, p.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetProject(ctx, p.ID); err != nil || got.Deployment != p.Deployment {
		t.Fatalf("configuration changed deployment: %+v, %v", got.Deployment, err)
	}
	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB().QueryRow(`SELECT count(*) FROM project_deployments`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphan deployments = %d, %v", count, err)
	}
	if _, err := s.GetProjectDeployment(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deployment of deleted project = %v, want ErrNotFound", err)
	}
}

func TestDeploymentCreationRejectsInvalidAndPartialMappings(t *testing.T) {
	s := openTestStore(t)
	for _, d := range []contracts.ProjectDeployment{
		{Mode: "INVALID", NodeID: contracts.LocalNodeID, Generation: 1},
		{Mode: "standalone", NodeID: " ", Generation: 1},
		{Mode: "standalone", NodeID: contracts.LocalNodeID, Generation: 0},
		{Mode: "standalone"},
	} {
		p := projectFixture()
		p.Deployment = d
		if err := s.CreateProject(t.Context(), p, configurationFixture()); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
			t.Fatalf("CreateProject with %+v: %v", d, err)
		}
	}
}

func TestUnavailableDeploymentKeepsOtherServersVisible(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	p, cfg := projectFixture(), configurationFixture()
	p.Health = contracts.HealthHealthy
	if err := s.CreateProject(ctx, p, cfg); err != nil {
		t.Fatal(err)
	}
	other := p
	other.ID, other.Slug, cfg.General.Domain = "project-2", "other", "other.example.com"
	if err := s.CreateProject(ctx, other, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{
		`UPDATE project_deployments SET mode='HA' WHERE project_id=?`,
		`UPDATE project_deployments SET mode='standalone',node_id=' ' WHERE project_id=?`,
		`UPDATE project_deployments SET node_id='local',generation='invalid' WHERE project_id=?`,
		`DELETE FROM project_deployments WHERE project_id=?`,
	} {
		if _, err := s.DB().Exec(change, p.ID); err != nil {
			t.Fatal(err)
		}
		if d, err := s.GetProjectDeployment(ctx, p.ID); !errors.Is(err, contracts.ErrDeploymentUnavailable) || d == contracts.LocalDeployment() {
			t.Fatalf("unsafe deployment after %s: %+v, %v", change, d, err)
		}
		if d, err := s.GetProjectDeployment(ctx, other.ID); err != nil || d != contracts.LocalDeployment() {
			t.Fatalf("healthy mapping = %+v, %v", d, err)
		}
		list, err := s.ListProjects(ctx)
		if err != nil || len(list) != 2 || list[0].Deployment == contracts.LocalDeployment() || list[0].Health != contracts.HealthUnknown || list[1].Deployment != contracts.LocalDeployment() || list[1].Health != contracts.HealthHealthy {
			t.Fatalf("list after %s: %+v, %v", change, list, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetProjectDeployment(ctx, other.ID); err == nil || errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("database failure must block dispatch without terminalizing the operation: %v", err)
	}
}

package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestBackupScopeUpgrade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	legacy := seedPreDeploymentStore(t, path)
	for _, name := range []string{"017_project_deployments.sql", "018_node_scoped_ports.sql", "019_managed_nodes.sql", "020_operation_targets.sql", "021_database_backups.sql"} {
		script, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(string(script)); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(`INSERT INTO schema_migrations VALUES (?,?)`, name[:3], formatTime(nodeTime)); err != nil {
			t.Fatal(err)
		}
	}
	req := contracts.DatabaseBackupRequest{BackupID: "base", ProjectID: "p", Slug: "bee", Revision: 6}
	digest := strings.Repeat("a", 64)
	proof := contracts.DatabaseBackup{
		DatabaseBackupRequest: req, Format: contracts.DatabaseBackupFormat, CreatedAt: time.Now().UTC(),
		PostgresVersion: 170006, ImageID: "sha256:" + digest, TemplateSHA256: digest, SystemID: "123",
		Timeline: 1, StartLSN: "0/100", EndLSN: "0/200", Bytes: 42, SHA256: digest,
	}
	manifest, err := json.Marshal(proof)
	if err != nil || strings.Contains(string(manifest), `"scope"`) || strings.Contains(string(manifest), `"assets"`) ||
		strings.Contains(string(manifest), `"coordinateStorage"`) || strings.Contains(string(manifest), `"storageLockMs"`) {
		t.Fatal("changed legacy manifest encoding")
	}
	const timestamp = "2026-09-02T00:00:00Z"
	if _, err := legacy.Exec(`
 INSERT INTO operations(id,project_id,type,status,progress,created_at)
 VALUES ('base','p','BACKUP','SUCCEEDED',100,?), ('pending','p','BACKUP','QUEUED',0,?)`, timestamp, timestamp); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`
 INSERT INTO database_backups(operation_id,project_id,slug,revision,manifest_json,created_at)
 VALUES ('base','p','bee',6,?,?), ('pending','p','bee',6,NULL,?)`,
		string(manifest), timestamp, timestamp); err != nil {
		t.Fatal(err)
	}
	// Upgrade in two stages so a queued v22 local point also crosses v23.
	scopeMigration, err := migrationFiles.ReadFile("migrations/022_backup_scope.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(string(scopeMigration)); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`
 INSERT INTO schema_migrations VALUES (22,'2026-09-02T00:00:00Z');
 INSERT INTO operations(id,project_id,type,status,progress,created_at)
 VALUES ('point','p','BACKUP','QUEUED',0,'2026-09-01T00:00:00Z');
 INSERT INTO database_backups(operation_id,project_id,slug,revision,scope,created_at)
 VALUES ('point','p','bee',6,'local','2026-09-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	jobs, err := s.BackupHistory(ctx, "p")
	if err != nil || len(jobs) != 3 || jobs[0].Scope != "" || jobs[1].Scope != "" || jobs[1].Backup == nil || *jobs[1].Backup != proof ||
		jobs[2].Scope != contracts.BackupScopeLocal || jobs[2].CoordinateStorage {
		t.Fatalf("lost old backup history: %v", err)
	}
	pending, err := s.BackupRequest(ctx, contracts.Operation{ID: "pending", ProjectID: "p"})
	req.BackupID = "pending"
	if err != nil || pending != req {
		t.Fatalf("upgraded request changed: %v", err)
	}
	point, err := s.BackupRequest(ctx, contracts.Operation{ID: "point", ProjectID: "p"})
	if err != nil || point.Scope != contracts.BackupScopeLocal || point.CoordinateStorage {
		t.Fatalf("legacy point now coordinates Storage: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE database_backups SET coordinate_storage=1 WHERE operation_id='point'`); err == nil {
		t.Fatal("upgraded coordination choice is mutable")
	}
	if _, err := s.DB().Exec(`UPDATE database_backups SET scope='local' WHERE operation_id='pending'`); err == nil {
		t.Fatal("queued backup scope is mutable")
	}
	if _, err := s.DB().Exec(`UPDATE database_backups SET manifest_json=NULL WHERE operation_id='base'`); err == nil {
		t.Fatal("migration weakened immutable backup evidence")
	}
	// Simulate evidence written by a faulty sender. Its identifiers and
	// asset summary are valid, but this operation only requested a database.
	proof.BackupID, proof.Scope = "pending", contracts.BackupScopeLocal
	proof.Assets = contracts.LocalBackupAssets{SHA256: digest, Files: 1, Bytes: 42}
	manifest, err = json.Marshal(proof)
	if err != nil || proof.Validate(proof.DatabaseBackupRequest) != nil {
		t.Fatal("invalid local point fixture")
	}
	if _, err := s.DB().Exec(`UPDATE database_backups SET manifest_json=? WHERE operation_id='pending'`, string(manifest)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BackupHistory(ctx, "p"); !errors.Is(err, contracts.ErrBackupInvalid) {
		t.Fatal("history trusted the manifest's self-declared scope")
	}
}

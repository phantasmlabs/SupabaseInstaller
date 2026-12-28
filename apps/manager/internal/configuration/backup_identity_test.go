package configuration

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/provisioner"
	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func migrationFixture(t *testing.T, slug string) (*Orchestrator, contracts.ProjectSecrets, contracts.Project) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cipher, err := managersecrets.NewCipher(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := (managersecrets.CryptoGenerator{}).Generate()
	if err != nil {
		t.Fatal(err)
	}
	p := contracts.Project{ID: "fixture-project", Slug: slug, Name: "Migration", Status: contracts.ProjectStatusRunning, Health: contracts.HealthHealthy, Deployment: contracts.LocalDeployment(), ConfigurationRevision: 1, Services: contracts.Services{Database: true}, Preset: contracts.PresetLightweight, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	cfg := contracts.ProjectConfiguration{Revision: 1, Services: p.Services, General: contracts.GeneralConfig{Domain: "migration.example.com", SiteURL: "https://migration.example.com", SupabaseVersion: "self-hosted/v0.8.7"}}
	var secrets []store.SecretMutation
	for name, value := range map[string]string{"database-password": keys.DatabasePassword, "jwt-secret": keys.JWTSecret, "anon-key": keys.AnonKey, "service-role-key": keys.ServiceRoleKey} {
		enc, err := cipher.Encrypt(p.ID, name, []byte(value))
		if err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, store.SecretMutation{Kind: name, Envelope: enc})
	}
	if err = db.CreateProjectWithSecrets(t.Context(), p, cfg, secrets); err != nil {
		t.Fatal(err)
	}
	return NewOrchestrator(db, nil, cipher), keys, p
}

type migrationProbe struct {
	requests []contracts.BackupIdentityMigration
}

func (m *migrationProbe) MigrateBackupIdentity(_ context.Context, req contracts.BackupIdentityMigration) error {
	m.requests = append(m.requests, req)
	return &provisioner.ClientError{Status: 409}
}
func TestAutomaticIdentityUpgradeStopsOnConflict(t *testing.T) {
	o, keys, p := migrationFixture(t, "upgrade")
	probe := &migrationProbe{}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	o.RunBackupIdentityUpgrade(ctx, probe)
	if ctx.Err() != nil || len(probe.requests) != 1 || probe.requests[0] != contracts.NewBackupIdentityMigration(p.ID, p.Slug, 1, keys) {
		t.Fatal("expected a single authenticated migration and terminal conflict")
	}
	if err := o.store.UpdateProjectStatus(ctx, p.ID, contracts.ProjectStatusStopped, contracts.HealthStopped); err != nil {
		t.Fatal(err)
	}
	if err := o.migrateBackupIdentity(ctx, probe, p); err != errMigrationPending || len(probe.requests) != 1 {
		t.Fatal("stopped project reached provisioner")
	}
}

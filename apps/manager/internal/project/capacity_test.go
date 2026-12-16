package project

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestProjectCapacityAdmission(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cipher, err := managersecrets.NewCipher(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfiguration(contracts.PresetStandard)
	cfg.General = contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	p := contracts.Project{ID: "capacity", Slug: "bee", Domain: cfg.General.Domain, SiteURL: cfg.General.SiteURL, SupabaseVersion: cfg.General.SupabaseVersion, Services: cfg.Services, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := db.CreateProject(ctx, p, cfg); err != nil {
		t.Fatal(err)
	}
	svc := NewConfigurationService(db, cipher, time.Now)
	dbConfig := cfg.Database
	dbConfig.Capacity = &contracts.ProjectCapacity{
		REST: contracts.ServiceCapacity{Replicas: 1, Pool: 10, CPUMillis: 250, MemoryMiB: 128}, Auth: contracts.ServiceCapacity{Replicas: 1, Pool: 8},
		Storage: contracts.ServiceCapacity{Replicas: 1, Pool: 6}, Functions: contracts.ServiceCapacity{Replicas: 1, Pool: 8},
		Supavisor: contracts.ServiceCapacity{Replicas: 1}, Gateway: contracts.ServiceCapacity{Replicas: 1},
		Operations: 10, Reconnect: 5,
	}
	patch := contracts.ConfigurationPatch{ExpectedRevision: 1, Database: &dbConfig}
	dbConfig.MaxConnections = 97
	var invalid *ValidationError
	if _, err := svc.PreparePatch(ctx, p.ID, patch); !errors.As(err, &invalid) || invalid.Fields["database.maxConnections"] == "" {
		t.Fatal("accepted zero headroom", err)
	}
	dbConfig.MaxConnections++
	if _, err := admitProjectPatch(svc, p.ID, patch); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetDesired(ctx, p.ID)
	if err != nil || got.Configuration.Database.Capacity == nil || *got.Configuration.Database.Capacity != *dbConfig.Capacity {
		t.Fatal("capacity not persisted", err)
	}
	pool := cfg.Pooler
	pool.PoolSize++
	if _, err := svc.PreparePatch(ctx, p.ID, contracts.ConfigurationPatch{ExpectedRevision: 2, Pooler: &pool}); !errors.As(err, &invalid) || invalid.Fields["database.maxConnections"] == "" {
		t.Fatal("pool adjustment skipped stored budget", err)
	}
}

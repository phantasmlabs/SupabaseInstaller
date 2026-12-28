package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBackupIdentityMigrationProof(t *testing.T) {
	keys := ProjectSecrets{JWTSecret: strings.Repeat("jwt-secret", 4), DatabasePassword: "db-private", AnonKey: "anon-private", ServiceRoleKey: "role-private", SupabasePublishableKey: "publishable-private", SupabaseSecretKey: "secret-private", AnonKeyAsymmetric: "asym-anon-private", ServiceRoleKeyAsymmetric: "asym-role-private", JWTKeys: "keys-private", JWTJWKS: "jwks-private"}
	makeReq := func(k ProjectSecrets) BackupIdentityMigration {
		return NewBackupIdentityMigration("project", "bee", 1, k)
	}
	req := makeReq(keys)
	raw, err := json.Marshal(req)
	if err != nil || !req.Valid() || strings.Contains(string(raw), "private") || strings.Contains(string(raw), keys.JWTSecret) {
		t.Fatal("unsafe migration request")
	}
	if req.Proof == NewBackupIdentityMigration("other", "bee", 1, keys).Proof || req.Proof == NewBackupIdentityMigration("project", "other", 1, keys).Proof || req.Proof == NewBackupIdentityMigration("project", "bee", 2, keys).Proof {
		t.Fatal("migration proof is not scoped to this revision and project")
	}
	for i, change := range []func(*ProjectSecrets){
		func(k *ProjectSecrets) { k.JWTSecret += "x" },
		func(k *ProjectSecrets) { k.DatabasePassword += "x" },
		func(k *ProjectSecrets) { k.AnonKey += "x" },
		func(k *ProjectSecrets) { k.ServiceRoleKey += "x" },
		func(k *ProjectSecrets) { k.SupabasePublishableKey += "x" },
		func(k *ProjectSecrets) { k.SupabaseSecretKey += "x" },
		func(k *ProjectSecrets) { k.AnonKeyAsymmetric += "x" },
		func(k *ProjectSecrets) { k.ServiceRoleKeyAsymmetric += "x" },
		func(k *ProjectSecrets) { k.JWTKeys += "x" },
		func(k *ProjectSecrets) { k.JWTJWKS += "x" },
	} {
		changed := keys
		change(&changed)
		if makeReq(changed).Proof == req.Proof {
			t.Fatalf("identity field %d was ignored", i)
		}
	}
}

func TestIdentityHistoryBindsConfigurationAndReceipts(t *testing.T) {
	keys := ProjectSecrets{JWTSecret: strings.Repeat("a", 32), DatabasePassword: "private", AnonKey: "anon", ServiceRoleKey: "service"}
	req := NewBackupIdentityMigration("project", "bee", 45, keys)
	cfg := ProjectConfiguration{Revision: 45, Services: Services{Database: true}}
	h := IdentityHistory{Applied: "current", Rotation: "old", RotationRevision: 7}
	proof := h.Sign(req, cfg, nil, keys.JWTSecret)
	cfg.Revision = 43
	cfg.General.StudioPassword.Action = "retain"
	if proof == "" || proof != h.Sign(req, cfg, nil, keys.JWTSecret) {
		t.Fatal("legacy markers or counters not normalized")
	}
	if proof == h.Sign(req, cfg, []byte("X=1"), keys.JWTSecret) {
		t.Fatal("function variables not bound")
	}
	changed := h
	changed.Rotation = "foreign"
	if proof == changed.Sign(req, cfg, nil, keys.JWTSecret) {
		t.Fatal("rotation not bound")
	}
	cfg.General.Domain = "other.example.org"
	if proof == h.Sign(req, cfg, nil, keys.JWTSecret) {
		t.Fatal("configuration mismatch ignored")
	}
	cfg.General.StudioPassword.Action = "remove"
	if h.Sign(req, cfg, nil, keys.JWTSecret) != "" {
		t.Fatal("destructive marker normalized")
	}
}

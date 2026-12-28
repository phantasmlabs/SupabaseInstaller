package dbbackup

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/render"
	"supabase-manager/apps/provisioner/internal/secrets"
	"supabase-manager/internal/authkeys"
	"supabase-manager/internal/contracts"
)

func fixtureSigningKeys(t *testing.T, asymmetric bool) contracts.ProjectSecrets {
	t.Helper()
	keys, err := secrets.Generate(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if asymmetric {
		b, err := authkeys.Generate(rand.Reader, keys.JWTSecret)
		if err != nil {
			t.Fatal(err)
		}
		keys.SupabasePublishableKey, keys.SupabaseSecretKey = b.SupabasePublishableKey, b.SupabaseSecretKey
		keys.AnonKeyAsymmetric, keys.ServiceRoleKeyAsymmetric = b.AnonKeyAsymmetric, b.ServiceRoleKeyAsymmetric
		keys.JWTKeys, keys.JWTJWKS = b.JWTKeys, b.JWTJWKS
	}
	return keys
}

func renderedFixture(t *testing.T, req contracts.DatabaseBackupRequest, keys contracts.ProjectSecrets) (contracts.ProjectConfiguration, officialtemplate.Snapshot, render.OutputFiles) {
	t.Helper()
	cfg := contracts.ProjectConfiguration{
		Auth:     contracts.AuthConfig{Enabled: true, JWTExpiry: 3600, Email: contracts.EmailAuthConfig{Enabled: true, AllowSignup: true}},
		Revision: req.Revision, General: contracts.GeneralConfig{Domain: "bee.example.com", SiteURL: "https://example.com"},
		Database:  contracts.DatabaseConfig{Version: "17"},
		Services:  contracts.Services{Gateway: true, Database: true, REST: true, Auth: true, Functions: true, Storage: true},
		Storage:   contracts.StorageConfig{Backend: contracts.StorageBackendLocal},
		Functions: contracts.FunctionsConfig{Variables: []contracts.FunctionVariable{{Name: "MY_VAR", ValueSet: true}}},
	}
	snapshot := officialtemplate.Snapshot{Ref: "self-hosted/v0.8.0", Files: map[string][]byte{}}
	for _, name := range []string{".env.example", "docker-compose.yml", "docker-compose.pg17.yml", "volumes/db/_supabase.sql", "volumes/functions/main/index.ts"} {
		data, err := os.ReadFile(filepath.Join("../../../../tests/testdata/runtime/files", name))
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Files[name] = data
	}
	h := sha256.New()
	for _, name := range snapshot.SortedNames() {
		h.Write([]byte(name + "\x00"))
		h.Write(snapshot.Files[name])
		h.Write([]byte{0})
	}
	snapshot.SHA256 = hex.EncodeToString(h.Sum(nil))
	compose, err := render.LoadOfficialCompose(cfg, snapshot.Files)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(compose)
	if err != nil {
		t.Fatal(err)
	}
	out, err := render.Project(render.Input{Slug: req.Slug, ProjectID: req.ProjectID, APIPort: 18001, Secrets: keys,
		Configuration: cfg, TemplateCompose: raw, TemplateFiles: snapshot.Files, TemplateEnv: snapshot.EnvExample(),
		RuntimeSecrets: map[string]string{"functions.MY_VAR": privateValue}, ProvisionerImageRef: "supabase-provisioner:test"})
	if err != nil {
		t.Fatal(err)
	}
	return cfg, snapshot, out
}

// Exercise the same Compose overlays, dotenv writer, generation pointer and
// template layout as reconcile. A fresh Storage service may have no objects.
func TestLocalPointRenderedProject(t *testing.T) {
	r, engine, _, req := repositoryFixture(t)
	r.engine = &pointTestEngine{testEngine: engine}
	req.Scope = contracts.BackupScopeLocal
	keys := fixtureSigningKeys(t, true)
	engine.jwt = keys.JWTSecret
	cfg, snapshot, out := renderedFixture(t, req, keys)
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, commit, err := root.StageRuntimeFiles(req.Slug, projectfs.RuntimeFiles{
		Compose: []byte(out.Compose), Env: []byte(out.Env), FunctionsEnv: []byte(out.FunctionsEnv),
		TemplateFiles: snapshot.Files, TemplateRef: snapshot.Ref, TemplateSHA256: snapshot.SHA256,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = commit(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root.BasePath(), req.Slug)
	meta, err := json.Marshal(projectfs.Metadata{ProjectID: req.ProjectID, Slug: req.Slug, Revision: req.Revision,
		Configuration: cfg, TemplateRef: snapshot.Ref, TemplateSHA256: snapshot.SHA256})
	if err != nil {
		t.Fatal(err)
	}
	fixtureWrite(t, filepath.Join(dir, "project.json"), string(meta))
	b, err := r.Create(t.Context(), req, dir, snapshot.SHA256, false)
	if err != nil || b.Assets.Objects != 0 || b.Assets.Functions != 0 || !b.Assets.Valid() {
		t.Fatalf("rendered project: %v (%+v)", err, b.Assets)
	}
}

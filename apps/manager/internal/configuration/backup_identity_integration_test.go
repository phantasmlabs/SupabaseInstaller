//go:build integration

package configuration

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/internal/nodeidentity"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/provisioner/integration"
	"supabase-manager/internal/contracts"
)

// Exercise the actual startup scan, encrypted Manager store, authenticated
// endpoint, workspace locks, Docker ownership checks and SQL transaction.
func TestStartupIdentityDocker(t *testing.T) {
	for _, node := range []string{"local", "remote-a"} {
		t.Run(node, func(t *testing.T) { startupIdentityDocker(t, node) })
	}
}
func startupIdentityDocker(t *testing.T, node string) {
	image := os.Getenv("SBI_TEST_BACKUP_IMAGE")
	if image == "" {
		t.Skip("set SBI_TEST_BACKUP_IMAGE to a cached Supabase PostgreSQL 17 image")
	}
	if image != "supabase/postgres:17.6.1.136" && image != "public.ecr.aws/supabase/postgres:17.6.1.156" {
		t.Fatal("unsupported fixture")
	}
	var suffix [8]byte
	rand.Read(suffix[:])
	o, keys, p := migrationFixture(t, "auto-"+hex.EncodeToString(suffix[:]))
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	physical := p.Slug
	if node != "local" {
		physical = contracts.RemoteProjectSlug(node, p.ID, p.Slug)
	}
	dir := filepath.Join(base, physical)
	rt := filepath.Join(dir, ".manager-runtime")
	generation := filepath.Join(rt, "generations/generation-1")
	if os.MkdirAll(generation, 0700) != nil || os.Symlink("generations/generation-1", filepath.Join(rt, "current")) != nil {
		t.Fatal("runtime setup")
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(generation, ".env"), "POSTGRES_PASSWORD="+keys.DatabasePassword+"\nJWT_SECRET="+keys.JWTSecret+"\nANON_KEY="+keys.AnonKey+"\nSERVICE_ROLE_KEY="+keys.ServiceRoleKey+"\n")
	metaPath := filepath.Join(dir, "project.json")
	snapshot, err := o.store.GetConfiguration(t.Context(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	template := filepath.Join(dir, ".manager-template", "files")
	if err := os.MkdirAll(template, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(template, "example"), "official")
	write(filepath.Join(generation, ".env.functions"), "")
	hash := sha256.Sum256([]byte("example\x00official\x00"))
	raw, _ := json.Marshal(map[string]any{"projectId": p.ID, "slug": physical, "projectName": p.Name, "revision": 1, "configuration": snapshot.Configuration, "templateSha256": hex.EncodeToString(hash[:])})
	write(metaPath, string(raw))
	write(filepath.Join(dir, "docker-compose.yml"), `services:
  db:
    image: `+image+`
    network_mode: none
    environment:
      POSTGRES_PASSWORD: `+keys.DatabasePassword+`
      POSTGRES_DB: postgres
      POSTGRES_HOST: /var/run/postgresql
      PGPORT: "5432"
    command: ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf", "-c", "listen_addresses=localhost"]
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres", "-h", "localhost"]
      interval: 1s
      retries: 60
    volumes:
      - ./volumes/db/data:/var/lib/postgresql/data
      - db-config:/etc/postgresql-custom
volumes:
  db-config:
    labels:
      io.supabase-manager.project-id: `+p.ID+"\n")
	ctx, cancel := context.WithTimeout(t.Context(), 160*time.Second)
	defer cancel()
	docker := func(ctx context.Context, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", "supabase-manager-" + physical}, args...)...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("compose %s failed: %v", args[0], err)
		}
		return strings.TrimSpace(string(out))
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 40*time.Second)
		defer stop()
		docker(cleanup, "down", "-v")
	}()
	docker(ctx, "up", "--wait", "-d", "--pull", "never")
	id := docker(ctx, "ps", "-q", "db")
	sql := func(query string) string {
		return docker(ctx, "exec", "-T", "db", "psql", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-U", "supabase_admin", "-d", "postgres", "-c", query)
	}
	if sql("SELECT current_setting('app.settings.jwt_secret',true) IS NULL AND current_setting('sbi.jwt_binding_v1',true) IS NULL") != "t" {
		t.Fatal("expected a new database")
	}
	token := rand.Text()
	server := httptest.NewServer(integration.LocalDockerHandler(t, base, token))
	defer server.Close()
	client := provisioner.NewClient(server.URL, token, server.Client())
	if node != "local" {
		if err := os.Mkdir(filepath.Join(base, ".node-bindings"), 0700); err != nil {
			t.Fatal(err)
		}
		owner, _ := json.Marshal(map[string]any{"Node": node, "Project": p.ID, "Slug": p.Slug, "Name": p.Name, "Installed": true})
		write(filepath.Join(base, ".node-bindings", physical+".json"), string(owner))
		remoteIdentityNode(t, o, base, node, p.ID)
		client = nil // No fallback to local Docker.
	}
	scan := func() {
		attempt, done := context.WithTimeout(ctx, 15*time.Second)
		defer done()
		o.RunBackupIdentityUpgrade(attempt, client)
		if attempt.Err() != nil {
			t.Fatal("startup scan did not finish")
		}
	}
	if node != "local" {
		claim := filepath.Join(base, ".node-bindings", physical+".json")
		valid, err := os.ReadFile(claim)
		if err != nil {
			t.Fatal(err)
		}
		foreign, _ := json.Marshal(map[string]any{"Node": node, "Project": "different-project", "Slug": p.Slug, "Name": p.Name, "Installed": true})
		write(claim, string(foreign))
		scan()
		if sql("SELECT current_setting('sbi.jwt_binding_v1',true) IS NULL") != "t" {
			t.Fatal("accepted conflicting remote ownership")
		}
		write(claim, string(valid))
	}
	// Deny unauthenticated access and conflicting legacy evidence before any write.
	req := contracts.NewBackupIdentityMigration(p.ID, p.Slug, 1, keys)
	if provisioner.NewClient(server.URL, rand.Text(), server.Client()).MigrateBackupIdentity(ctx, req) == nil {
		t.Fatal("accepted incorrect Manager token")
	}
	sql("CREATE TABLE public.upgrade_sentinel (v int); INSERT INTO public.upgrade_sentinel VALUES (42); ALTER DATABASE postgres SET app.settings.jwt_secret='conflict'")
	scan()
	if sql("SELECT current_setting('sbi.jwt_binding_v1',true) IS NULL AND current_setting('app.settings.jwt_secret')='conflict'") != "t" {
		t.Fatal("overwrote legacy evidence")
	}
	sql("ALTER DATABASE postgres RESET app.settings.jwt_secret")
	scan()
	var meta struct {
		BackupSystemID string
		Revision       int64
	}
	data, err := os.ReadFile(metaPath)
	if err != nil || json.Unmarshal(data, &meta) != nil || meta.Revision != 1 || meta.BackupSystemID == "" || meta.BackupSystemID != sql("SELECT system_identifier FROM pg_control_system()") {
		t.Fatal("missing verified enrollment")
	}
	if sql("SELECT length(current_setting('sbi.jwt_binding_v1'))=64 AND current_setting('app.settings.jwt_secret',true) IS NULL") != "t" {
		t.Fatal("missing proof or exposed secret")
	}
	// Simulate a crash after PostgreSQL committed but before metadata publication.
	write(metaPath, string(raw))
	scan()
	if repaired, e := os.ReadFile(metaPath); e != nil || string(repaired) != string(data) {
		t.Fatal("did not finish interrupted enrollment")
	}
	scan()
	if node == "local" {
		proof, e := o.InstallerProof(ctx, p)
		if e != nil {
			t.Fatal(e)
		}
		before := sql("SELECT current_setting('sbi.jwt_binding_v1')")
		if system, e := integration.InspectInstaller(t, base, p, proof, meta.BackupSystemID); e != nil || system != meta.BackupSystemID {
			t.Fatal("read-only identity check failed", e)
		}
		sql("ALTER DATABASE postgres SET app.settings.jwt_secret='wrong'")
		if _, e := integration.InspectInstaller(t, base, p, proof, meta.BackupSystemID); e == nil || sql("SELECT current_setting('app.settings.jwt_secret')") != "wrong" || before != sql("SELECT current_setting('sbi.jwt_binding_v1')") {
			t.Fatal("inspection ignored or altered conflicting evidence")
		}
		sql("ALTER DATABASE postgres RESET app.settings.jwt_secret")
		if raw, e := os.ReadFile(metaPath); e != nil || string(raw) != string(data) {
			t.Fatal("inspection changed metadata")
		}
		cold := p
		cold.Status, cold.Health = contracts.ProjectStatusStopped, contracts.HealthStopped
		if _, e := integration.InspectInstaller(t, base, cold, proof, meta.BackupSystemID); e == nil {
			t.Fatal("running server accepted as stopped")
		}
		docker(ctx, "stop", "db")
		if got, e := integration.InspectInstaller(t, base, cold, proof, meta.BackupSystemID); e != nil || got != meta.BackupSystemID {
			t.Fatal("cold verification failed", e)
		}
		if _, e := integration.InspectInstaller(t, base, cold, proof, "123"); e == nil || docker(ctx, "ps", "-q", "db") != "" || docker(ctx, "ps", "-aq", "db") != id {
			t.Fatal("cold evidence changed or project started")
		}
		docker(ctx, "start", "--wait", "db")
		if sql("SELECT v FROM public.upgrade_sentinel") != "42" || before != sql("SELECT current_setting('sbi.jwt_binding_v1')") {
			t.Fatal("changed database or binding")
		}
		exerciseHistoryRepair(t, o, p, client, meta.BackupSystemID, dir, scan, sql)
	}
	sql("ALTER DATABASE postgres SET sbi.jwt_binding_v1='conflict'")
	scan()
	if sql("SELECT current_setting('sbi.jwt_binding_v1')") != "conflict" {
		t.Fatal("overwrote conflict")
	}
	sql("ALTER DATABASE postgres RESET sbi.jwt_binding_v1")
	scan()
	if sql("SELECT current_setting('sbi.jwt_binding_v1',true) IS NULL") != "t" {
		t.Fatal("reissued a lost binding")
	}
	if sql("SELECT v FROM public.upgrade_sentinel") != "42" {
		t.Fatal("project data changed")
	}
	if docker(ctx, "ps", "-q", "db") != id {
		t.Fatal("recreated project")
	}
}

func remoteIdentityNode(t *testing.T, o *Orchestrator, base, node, id string) {
	t.Helper()
	ctx := t.Context()
	const addr = "10.1.1.1:9443"
	registry := nodes.New(o.store, o.cipher, 18000, 18100)
	key, err := nodeidentity.NewAgent(node, addr, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	inv, err := registry.Invite(ctx, nodes.Registration{ID: node, Address: addr, FailureDomain: "az-a", Fingerprint: nodeidentity.Fingerprint(key.Certificate)})
	if err != nil {
		t.Fatal(err)
	}
	proof, err := key.Enroll(node, 1, inv.Token)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := registry.Enroll(ctx, proof)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(integration.RemoteDockerHandler(t, base, node))
	srv.TLS, err = nodeidentity.PeerTLS(node, addr, 1, key, grant.ManagerCertificate, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	registry.RouteIntegrationDial(func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != addr {
			return nil, contracts.ErrDeploymentUnavailable
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	})
	if err = registry.Heartbeat(ctx, node, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = o.store.DB().ExecContext(ctx, "UPDATE project_deployments SET node_id=?, runtime_initialized=1 WHERE project_id=?", node, id); err != nil {
		t.Fatal(err)
	}
	o.Nodes = registry
}

func exerciseHistoryRepair(t *testing.T, o *Orchestrator, p contracts.Project, client *provisioner.Client, system, dir string, scan func(), sql func(string) string) {
	t.Helper()
	ctx := t.Context()
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := o.store.DB().ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	cfg := contracts.ProjectConfiguration{Revision: 45, Services: p.Services}
	cfg.Functions.Variables = []contracts.FunctionVariable{{Name: "APP_SETTING", ValueSet: true}}
	enc, err := o.cipher.Encrypt(p.ID, "functions.APP_SETTING", []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	execSQL(`INSERT INTO project_secrets(project_id,kind,envelope_version,nonce,ciphertext,updated_at) VALUES(?,'functions.APP_SETTING',?,?,?,CURRENT_TIMESTAMP)`, p.ID, enc.Version, enc.Nonce, enc.Ciphertext)
	canonical, _ := json.Marshal(cfg)
	execSQL("UPDATE projects SET config_revision=45,last_good_revision=45 WHERE id=?", p.ID)
	execSQL("UPDATE project_configuration SET config_json=? WHERE project_id=?", string(canonical), p.ID)
	execSQL(`INSERT INTO operations(id,project_id,type,status,created_at,finished_at) VALUES
    ('rotation',?,'UPDATE_CONFIG','ROLLED_BACK','2026-09-01','2026-09-02'),
    ('sync',?,'UPDATE_CONFIG','SUCCEEDED','2026-12-24','2026-12-25')`, p.ID, p.ID)
	execSQL(`INSERT INTO operation_configurations(operation_id,project_id,revision,config_json,operation_kind,created_at) VALUES
    ('rotation',?,7,'{"revision":7}','ROTATE_DATABASE_PASSWORD','2026-09-01'),
    ('sync',?,45,?,'SYNC_OFFICIAL_RUNTIME','2026-12-24')`, p.ID, p.ID, string(canonical))
	cfg.Revision = 43
	cfg.Functions.Variables[0].Value.Action = "retain"
	services := []string{"db"}
	rotation := map[string]any{"operationId": "rotation", "phase": "db-rotated", "expectedRevision": 6, "nextRevision": 7, "oldGeneration": "generation-2", "newGeneration": "generation-3"}
	receipts := map[string]any{
		"sync":            contracts.ReconcileProjectResponse{OperationID: "sync", ProjectID: p.ID, Revision: 43, EnabledServices: services},
		"rotation:rotate": contracts.RotateDatabasePasswordResponse{OperationID: "rotation", ProjectID: p.ID, Revision: 6, RolledBack: true, RuntimeChanged: true, Error: &contracts.APIError{Code: "ROTATE_DATABASE_PASSWORD_FAILED"}},
	}
	legacy := map[string]any{"projectId": p.ID, "slug": p.Slug, "projectName": p.Name, "revision": 43, "configuration": cfg, "backupSystemId": system, "enabledServices": services, "rotation": rotation, "idempotency": receipts}
	path := filepath.Join(dir, "project.json")
	variables := filepath.Join(dir, ".manager-runtime/current/.env.functions")
	write := func(path, value string) {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	old, _ := json.Marshal(legacy)
	write(path, string(old))
	candidate := filepath.Join(dir, ".manager-runtime/.candidate-123")
	if err := os.Mkdir(candidate, 0700); err != nil {
		t.Fatal(err)
	}
	var conflict *provisioner.ClientError
	if _, err := client.CleanWorkspace(ctx, p.Slug, contracts.WorkspaceCleanupOptions{}); !errors.As(err, &conflict) || conflict.Code != "WORKSPACE_ROTATION" {
		t.Fatal("cleanup bypassed journal")
	}
	blocked := func(reason string) {
		t.Helper()
		scan()
		if read() != string(old) {
			t.Fatalf("changed metadata on %s conflict", reason)
		}
		if _, err := os.Stat(candidate); err != nil {
			t.Fatal("cleanup modified blocked workspace")
		}
	}
	write(variables, "\nAPP_SETTING=other\n")
	blocked("function environment")
	write(variables, "\nAPP_SETTING=value\n")
	execSQL("UPDATE operations SET status='FAILED' WHERE id='rotation'")
	blocked("unconfirmed rollback")
	execSQL("UPDATE operations SET status='ROLLED_BACK' WHERE id='rotation'")
	execSQL("UPDATE operation_targets SET generation=2 WHERE operation_id='rotation'")
	blocked("operation target")
	execSQL("UPDATE operation_targets SET generation=1 WHERE operation_id='rotation'")
	if copies, _ := filepath.Glob(filepath.Join(dir, ".manager-runtime/pre-identity-*.json")); len(copies) != 0 {
		t.Fatal("conflict wrote recovery files")
	}
	sql("ALTER DATABASE postgres SET app.settings.jwt_secret='different'")
	blocked("legacy JWT")
	sql("ALTER DATABASE postgres RESET app.settings.jwt_secret")
	scan()
	var repaired struct {
		Revision       int64
		Configuration  contracts.ProjectConfiguration
		Rotation       json.RawMessage
		BackupSystemID string
		Idempotency    map[string]json.RawMessage
	}
	final := read()
	if json.Unmarshal([]byte(final), &repaired) != nil || repaired.Revision != 45 || repaired.Configuration.Revision != 45 || repaired.Rotation != nil || repaired.BackupSystemID != system || len(repaired.Idempotency) != 2 {
		t.Fatal("did not repair verified historical drift")
	}
	scan()
	if read() != final {
		t.Fatal("repeat scan changed metadata")
	}
	copies, _ := filepath.Glob(filepath.Join(dir, ".manager-runtime/pre-identity-*.json"))
	if len(copies) != 1 {
		t.Fatal("expected one original metadata copy")
	}
	saved, e := os.ReadFile(copies[0])
	if e != nil || string(saved) != string(old) {
		t.Fatal("metadata recovery copy differs")
	}
	result, err := client.CleanWorkspace(ctx, p.Slug, contracts.WorkspaceCleanupOptions{})
	if err != nil || result.TemporaryDirectories != 1 || len(result.Warnings) != 0 {
		t.Fatalf("cleanup after repair: %+v %v", result, err)
	}
	if _, err := os.Stat(candidate); !os.IsNotExist(err) {
		t.Fatal("abandoned candidate remains")
	}
}

//go:build integration

package configuration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
	raw, _ := json.Marshal(map[string]any{"projectId": p.ID, "slug": physical, "projectName": p.Name, "revision": 1, "configuration": contracts.ProjectConfiguration{Revision: 1, Services: p.Services}})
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
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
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

//go:build integration

package haapps

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgseed"
	"supabase-manager/internal/hapki"
)

// Run real Storage migrations and two replicas against PostgreSQL over TLS.
// HA_STORAGE_OBJECTS_LIVE replaces the HeadBucket fixture with an isolated HTTPS MinIO instance.
func TestLiveStorage(t *testing.T) {
	if os.Getenv("HA_STORAGE_LIVE") != "1" {
		t.Skip("set HA_STORAGE_LIVE=1 to use local Docker images")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	q := storageRequest(t)
	if os.Getenv("HA_COMBINED_LIVE") == "1" {
		q.Auth, q.AuthPool = 2, 8
		q.Supavisor, q.SupavisorPool, q.PoolerInternal, q.PoolerClients = 1, 3, 3, 30
	}
	scope := q.DCS.Workspace.Scope
	r := Runner{Root: t.TempDir(), LocalLogs: true}
	dir := filepath.Join(r.Root, ".ha-trust-a", q.DCS.Trust.ID, "postgres")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	keys, err := hapki.IssuePostgres(scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range keys[1] {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	launch := func(env []string, args ...string) string {
		out, err := docker(ctx, env, args...)
		id := strings.TrimSpace(string(out))
		if err != nil || !dockerID.MatchString(id) {
			t.Fatal(args[0], err)
		}
		return id
	}
	net := launch(nil, "network", "create", "--internal", scope)
	defer docker(context.Background(), nil, "network", "rm", net)
	t.Setenv("HA_STORAGE_S3_ENDPOINT", "https://writer-c:9000")
	t.Setenv("HA_STORAGE_S3_CA_FILE", filepath.Join(dir, "pg-ca.crt"))
	q.StorageBackendSHA256 = contracts.HAStorageBackendSHA256("https://writer-c:9000", "ha-objects", "us-east-1")
	objects := os.Getenv("HA_STORAGE_OBJECTS_LIVE") == "1"
	if objects {
		defer startObjectStore(t, ctx, scope, dir, keys[1]["pg-server.crt"], keys[1]["pg-server.key"])()
	} else {
		s3 := launch(nil, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "writer-c", "--mount", "type=bind,src="+dir+",dst=/cert,readonly", "--entrypoint", "node", storageImage, "-e", `
const fs=require("fs")
require("https").createServer({key:fs.readFileSync("/cert/pg-server.key"),cert:fs.readFileSync("/cert/pg-server.crt")},(req,res)=>{
const ok=req.method==="HEAD" && req.url.split("?")[0].replace(/\/$/,"")==="/ha-objects" && req.headers.authorization?.startsWith("AWS4-HMAC-SHA256 Credential=private-access-id/")
res.writeHead(ok ? 200 : 403).end()
}).listen(9000)`)
		defer docker(context.Background(), nil, "rm", "-fv", s3)
	}
	pg := launch([]string{"LAB_PASS=" + q.Password, "META_PASS=" + hapgseed.PoolMetadataPassword(q.Password, q.DCS.Workspace.ManifestSHA256)}, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "writer-a", "--network-alias", "writer-b", "--tmpfs", "/tmp:mode=1777", "--user", "root", "--entrypoint", "/bin/sh", "--mount", "type=bind,src="+dir+",dst=/cert,readonly", "-e", "LAB_PASS", "-e", "META_PASS", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
cp /cert/pg-server.* /tmp/
chmod 0600 /tmp/pg-server.*
chown postgres /tmp/pg-server.*
su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U postgres
printf "local all all trust\nhostssl postgres authenticator,supabase_storage_admin,supabase_auth_admin all scram-sha-256\nhostssl _supabase ha_pool_meta all scram-sha-256\nhost all all all reject\n" >/tmp/lab/pg_hba.conf
su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/pg-server.crt -c ssl_key_file=/tmp/pg-server.key" -w start
psql -h /tmp -U postgres -v ON_ERROR_STOP=1 <<'SQL'
\getenv pw LAB_PASS
CREATE ROLE anon NOLOGIN;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD :'pw';
GRANT anon TO authenticator;
CREATE ROLE authenticated NOLOGIN;
CREATE ROLE service_role NOLOGIN BYPASSRLS;
CREATE ROLE supabase_storage_admin LOGIN NOINHERIT PASSWORD :'pw';
GRANT CREATE ON DATABASE postgres TO supabase_storage_admin;
GRANT anon, authenticated, service_role TO supabase_storage_admin;
CREATE SCHEMA storage AUTHORIZATION supabase_storage_admin;
GRANT USAGE ON SCHEMA storage TO service_role;
ALTER DEFAULT PRIVILEGES FOR ROLE supabase_storage_admin IN SCHEMA storage GRANT ALL ON TABLES TO service_role;
ALTER DEFAULT PRIVILEGES FOR ROLE supabase_storage_admin IN SCHEMA storage GRANT ALL ON SEQUENCES TO service_role;
CREATE ROLE supabase_auth_admin LOGIN NOINHERIT PASSWORD :'pw';
CREATE SCHEMA auth AUTHORIZATION supabase_auth_admin;
ALTER ROLE supabase_auth_admin SET search_path TO auth;
CREATE SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS "uuid-ossp" SCHEMA extensions;
CREATE EXTENSION IF NOT EXISTS pgcrypto SCHEMA extensions;
CREATE FUNCTION auth.uid() RETURNS uuid LANGUAGE sql AS 'SELECT NULL::uuid';
ALTER FUNCTION auth.uid() OWNER TO supabase_auth_admin;
GRANT USAGE ON SCHEMA auth,extensions TO supabase_storage_admin;
ALTER ROLE supabase_storage_admin SET search_path TO storage, public, extensions;
\getenv meta META_PASS
CREATE ROLE ha_pool_meta LOGIN PASSWORD :'meta';
CREATE DATABASE _supabase;
\c _supabase
CREATE SCHEMA _supavisor AUTHORIZATION ha_pool_meta;
ALTER ROLE ha_pool_meta IN DATABASE _supabase SET search_path TO _supavisor, pg_catalog;
SQL
touch /tmp/ready
sleep 150`)
	defer docker(context.Background(), nil, "rm", "-fv", pg)
	if _, err := docker(ctx, nil, "exec", pg, "sh", "-ec", "for i in $(seq 1 30); do test ! -f /tmp/ready || exit 0; sleep 1; done; exit 1"); err != nil {
		t.Fatal("database unavailable", err)
	}
	stop := q
	stop.Action, stop.DCS.Action, stop.Password, stop.JWTSecret = "stop", "stop", "", ""
	defer func() {
		if err := r.Apply(context.Background(), stop); err != nil {
			t.Error("cleanup", err)
		}
	}()
	for _, action := range []string{"probe", "start", "check"} {
		current := q
		current.Action = action
		if action != "start" {
			current.Password, current.JWTSecret = "", ""
		}
		if err := r.Apply(ctx, current); err != nil {
			t.Fatal("storage", action, err)
		}
	}
	if objects {
		verifySharedObjects(t, ctx, scope)
	}
}

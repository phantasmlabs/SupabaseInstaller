//go:build integration

package haapps

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/hapgseed"
	"supabase-manager/internal/hapki"
)

// With only writer-a reachable, a successful SQL query exercises both Supavisor listeners. All containers use an isolated internal network.
func TestLiveSupavisor(t *testing.T) {
	if os.Getenv("HA_SUPAVISOR_LIVE") != "1" {
		t.Skip("set HA_SUPAVISOR_LIVE=1 to use local Docker images")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	q := request(t)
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
	for name, body := range keys[0] {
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
	pg := launch([]string{"LAB_PASS=" + q.Password, "META_PASS=" + hapgseed.PoolMetadataPassword(q.Password, q.DCS.Workspace.ManifestSHA256)}, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "writer-a", "--tmpfs", "/tmp:mode=1777", "--user", "root", "--entrypoint", "/bin/sh", "--mount", "type=bind,src="+dir+",dst=/cert,readonly", "-e", "META_PASS", "-e", "LAB_PASS", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
cp /cert/pg-server.* /tmp/
chmod 0600 /tmp/pg-server.*
chown postgres /tmp/pg-server.*
su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U postgres
printf "local all all trust\nhostssl postgres authenticator all scram-sha-256\nhostssl _supabase ha_pool_meta all scram-sha-256\nhost all all all reject\n" >/tmp/lab/pg_hba.conf
su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/pg-server.crt -c ssl_key_file=/tmp/pg-server.key" -w start
psql -h /tmp -U postgres -v ON_ERROR_STOP=1 <<'SQL'
\getenv pw LAB_PASS
CREATE ROLE anon NOLOGIN;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD :'pw';
GRANT anon TO authenticator;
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

	q.Supavisor, q.SupavisorPool, q.PoolerClients, q.PoolerInternal = 1, 3, 30, 3
	m := r.member(q, "supavisor", 1)
	image, err := docker(ctx, nil, "image", "inspect", "--format", "{{.Id}}", supavisorImage)
	if err != nil {
		t.Fatal("Supavisor image unavailable")
	}
	m.image = strings.TrimSpace(string(image))
	m.network = net
	env, args := m.create(q)
	id := launch(env, args...)
	defer docker(context.Background(), nil, "rm", "-fv", id)
	for _, action := range []string{"start", "restart"} {
		if _, err := docker(ctx, nil, "container", action, id); err != nil {
			t.Fatal(err)
		}
		if err := m.health(ctx, id, probeImage, docker); err != nil {
			t.Fatal("Supavisor health", action, err)
		}
		out, err := docker(ctx, nil, "exec", pg, "sh", "-ec", `
 export PGPASSWORD="$LAB_PASS" PGCONNECT_TIMEOUT=1 PGSSLMODE=disable
 for port in 5432 6543; do
   for i in $(seq 1 12); do
     if psql -h supavisor-a-1 -p "$port" -U authenticator.`+q.DCS.Workspace.ServerID+`-a-1 -d postgres -Atc "SELECT current_user"; then break; fi
     test "$i" != 12 || exit 1
     sleep .4
   done
 done`)
		if err != nil || strings.TrimSpace(string(out)) != "authenticator\nauthenticator" {
			t.Fatal("SQL through Supavisor failed", action, err)
		}
	}
}

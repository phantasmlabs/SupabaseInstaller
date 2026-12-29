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
	"supabase-manager/internal/haappgateway"
	"supabase-manager/internal/hapki"
)

// This isolated network has two Auth replicas and one TLS PostgreSQL server.
// Sign up on one replica and authenticate the resulting token on the other.
func TestLiveAuth(t *testing.T) {
	if os.Getenv("HA_AUTH_LIVE") != "1" {
		t.Skip("set HA_AUTH_LIVE=1 to use local Docker images")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	q := request(t)
	q.Auth, q.AuthPool = 2, 8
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
	pg := launch([]string{"LAB_PASS=" + q.Password}, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "writer-b", "--tmpfs", "/tmp:mode=1777", "--user", "root", "--entrypoint", "/bin/sh", "--mount", "type=bind,src="+dir+",dst=/cert,readonly", "-e", "LAB_PASS", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
cp /cert/pg-server.* /tmp/
chmod 0600 /tmp/pg-server.*
chown postgres /tmp/pg-server.*
su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U postgres
echo "hostssl postgres authenticator,supabase_auth_admin samenet scram-sha-256" >>/tmp/lab/pg_hba.conf
su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/pg-server.crt -c ssl_key_file=/tmp/pg-server.key" -w start
psql -h /tmp -U postgres -v ON_ERROR_STOP=1 <<'SQL'
\getenv pw LAB_PASS
CREATE ROLE anon NOLOGIN;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD :'pw';
GRANT anon TO authenticator;
CREATE ROLE authenticated NOLOGIN;
CREATE ROLE service_role NOLOGIN;
CREATE ROLE supabase_auth_admin LOGIN NOINHERIT PASSWORD :'pw';
CREATE SCHEMA auth AUTHORIZATION supabase_auth_admin;
ALTER ROLE supabase_auth_admin SET search_path TO auth;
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
	if err := r.Apply(ctx, q); err != nil {
		t.Fatal("start private Auth replicas", err)
	}
	w := q.DCS.Workspace
	cfg, err := haappgateway.Render([]contracts.HAApp{{
		ID: q.ID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, ServerID: w.ServerID, DCSID: q.DCS.ID, WorkspaceID: w.ID,
		SystemID: q.SystemID, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, State: "running",
		Rest: q.Rest, Functions: q.Functions, Auth: q.Auth,
	}})
	if err != nil {
		t.Fatal(err)
	}
	gateway := launch(nil, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "managed-gateway", "--read-only", "--cap-drop=ALL", "--entrypoint", "/usr/local/bin/envoy", "envoyproxy/envoy:v1.39.6", "--concurrency", "1", "--config-yaml", string(cfg))
	defer docker(context.Background(), nil, "rm", "-fv", gateway)
	if _, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network", scope, "--entrypoint", "node", probeImage, "-e", `
const api = n => 'http://auth-a-'+n+':9999';
(async()=>{
const response = await fetch(api(1)+'/signup', {method:'POST',headers:{'Content-Type':'application/json'}, body:JSON.stringify({email:'ha-user@example.com',password:require('crypto').randomBytes(24).toString('hex')})});
if(!response.ok) process.exit(2);
const signup=await response.json();
if (!signup.access_token || !signup.user.id) process.exit(3);
const lookup=await fetch(api(2)+'/user',{headers:{Authorization:'Bearer '+signup.access_token}});
if(!lookup.ok || (await lookup.json()).id!==signup.user.id) process.exit(4);
for(let i=0;i<25;i++){
    try{
        const via=await fetch('http://managed-gateway:8080/auth/v1/user',{headers:{Authorization:'Bearer '+signup.access_token}});
        if(via.ok && (await via.json()).id===signup.user.id) return;
    }catch{}
    await new Promise(r=>setTimeout(r,500))
}
process.exit(6)
})().catch(()=>process.exit(5))
`); err != nil {
		t.Fatal("cross-replica signup, login and private gateway", err)
	}
}

//go:build integration

package haapps

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haappgateway"
	"supabase-manager/internal/hapki"
)

// Real streaming replication, both PostgREST processes and Envoy on a
// disposable internal Docker network. No host ports or external downloads.
func TestLiveReadSplit(t *testing.T) {
	if os.Getenv("HA_APPS_LIVE") != "1" {
		t.Skip("set HA_APPS_LIVE=1 to use local Docker images")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	q := request(t)
	w := q.DCS.Workspace
	r := Runner{Root: t.TempDir(), ReadReplicas: true}
	keys, err := hapki.IssuePostgres(w.Scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	guard, err := os.ReadFile("../hapgseed/read_guard.sql")
	if err != nil {
		t.Fatal(err)
	}
	run := func(env []string, args ...string) string {
		t.Helper()
		out, err := docker(ctx, env, args...)
		if err != nil {
			t.Fatalf("docker %s: %v %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	network := run(nil, "network", "create", "--internal", w.Scope)
	defer docker(context.Background(), nil, "network", "rm", network)
	var db [2]string
	for _, i := range []int{1, 0} {
		seat := string(rune('a' + i))
		dir := filepath.Join(r.Root, ".ha-trust-"+seat, q.DCS.Trust.ID, "postgres")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for name, data := range keys[i] {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		args := []string{"run", "-d", "--pull=never", "--network", w.Scope, "--network-alias", "pg-" + seat, "--tmpfs", "/tmp:mode=1777", "--user", "root", "--entrypoint", "/bin/sh", "--mount", "type=bind,src=" + dir + ",dst=/cert,readonly", "-e", "LAB_PASS"}
		script := `
cp /cert/pg-server.* /tmp/
chmod 0600 /tmp/pg-server.*
cp /cert/pg-ca.crt /tmp/
chown postgres /tmp/pg-*
export PGUSER=supabase_admin PGDATABASE=postgres PGHOST=/tmp
start(){
 su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/pg-server.crt -c ssl_key_file=/tmp/pg-server.key" -w start
}
`
		if i == 1 {
			args = append(args, "--network-alias", "writer-b")
			script += `
su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U supabase_admin
echo 'hostssl postgres authenticator samenet scram-sha-256' >>/tmp/lab/pg_hba.conf
echo 'hostssl replication repl samenet scram-sha-256' >>/tmp/lab/pg_hba.conf
start
psql -v ON_ERROR_STOP=1 <<'SQL'
\getenv pw LAB_PASS
CREATE ROLE anon; CREATE ROLE authenticated; CREATE ROLE service_role;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD :'pw';
CREATE ROLE repl REPLICATION LOGIN PASSWORD :'pw';
GRANT anon TO authenticator;
CREATE VIEW origin AS SELECT pg_is_in_recovery() AS standby;
CREATE TABLE items (id int primary key);
GRANT SELECT ON origin TO anon;
GRANT INSERT,SELECT ON items TO anon;
CREATE FUNCTION public.whereami() RETURNS boolean STABLE LANGUAGE sql AS 'SELECT pg_is_in_recovery()';
` + string(guard) + `
SQL
(while sleep 1; do psql -qc "select pg_logical_emit_message(false,'sbi','tick')" >/dev/null; done) &
`
		} else {
			script += `
export PGPASSWORD="$LAB_PASS"
su-exec postgres pg_basebackup -D /tmp/lab -d "host=pg-b port=5432 user=repl sslmode=verify-full sslrootcert=/tmp/pg-ca.crt" -c fast -R -X stream
start
`
		}
		db[i] = run([]string{"LAB_PASS=" + q.Password}, append(args, "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", script+"touch /tmp/ready; sleep 150")...)
		defer docker(context.Background(), nil, "rm", "-fv", db[i])
		if _, err := docker(ctx, nil, "exec", db[i], "sh", "-ec", "for i in $(seq 1 25); do test ! -f /tmp/ready || exit 0; sleep 1; done; exit 1"); err != nil {
			t.Fatal("database", seat, err, run(nil, "logs", db[i]))
		}
	}
	stop := q
	stop.Action, stop.DCS.Action, stop.Password, stop.JWTSecret = "stop", "stop", "", ""
	defer func() {
		if err := r.Apply(context.Background(), stop); err != nil {
			t.Error("cleanup", err)
		}
	}()
	if err := r.Apply(ctx, q); err != nil {
		t.Fatal("start", err)
	}
	cfg, err := haappgateway.RenderWithReaders([]contracts.HAApp{{ID: q.ID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, ServerID: w.ServerID, DCSID: q.DCS.ID, WorkspaceID: w.ID, SystemID: q.SystemID, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, State: "running", Rest: q.Rest, Functions: q.Functions}})
	if err != nil {
		t.Fatal(err)
	}
	gw := run(nil, "run", "-d", "--pull=never", "--network", w.Scope, "--network-alias", "gateway", "--read-only", "--cap-drop=ALL", "--entrypoint", "/usr/local/bin/envoy", "envoyproxy/envoy:v1.39.6", "--concurrency", "1", "--config-yaml", string(cfg))
	defer docker(context.Background(), nil, "rm", "-fv", gw)
	probe := func(expect bool, attempts int, extra string) {
		t.Helper()
		script := fmt.Sprintf(`const base='http://gateway:8080/rest/v1/';
 const headers={'x-sbi-read-consistency':'eventual'};
 async function check(path, expected, options={}){
 const res=await fetch(base+path, options), body=await res.text();
 if(!res.ok || body!==expected)throw Error(path+' '+res.status+' '+body);
 }
 (async()=>{
 for(let i=0;i<%d;i++){
 try{await check('origin?select=standby','[{"standby":%t}]',{headers});break}
 catch(e){if(i===%d-1) throw e; await new Promise(r=>setTimeout(r,250))}
 }
 %s
 })().catch(e=>{console.log(e.message);process.exit(1)})`, attempts, expect, attempts, extra)
		out, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network", w.Scope, "--entrypoint", "node", probeImage, "-e", script)
		if err != nil {
			t.Fatalf("expected standby %v: %v %s gateway: %s", expect, err, out, run(nil, "logs", "--tail", "10", gw))
		}
	}
	probe(true, 40, `
 await check('origin','[{"standby":false}]');
 await check('origin','',{method:'HEAD',headers});
 await check('origin','[{"standby":false}]',{headers:{...headers,'x-http-method-override':'POST'}});
 const blocked=await fetch('http://rest-ro-a-1:3000/items',{method:'POST',headers:{'content-type':'application/json'},body:'{"id":9}'});
 if(blocked.ok)throw Error('direct write accepted by read service');
 await check('origin','[{"standby":false}]',{headers:{'x-sbi-read-consistency':'strong'}});
 await check('rpc/whereami','false',{headers});
 await check('items','',{method:'POST',headers:{...headers,'content-type':'application/json'},body:'{"id":7}'});
 await check('items','[{"id":7}]');`)
	replay := func(action string) {
		run(nil, "exec", db[0], "psql", "-h", "/tmp", "-U", "supabase_admin", "postgres", "-c", "select pg_wal_replay_"+action+"()")
	}
	replay("pause")
	probe(false, 1, "")
	replay("resume")
	probe(true, 40, "")
	// Loss of the entire read process must not strand opted-in reads.
	ro := r.member(q, "rest-ro", 1)
	run(nil, "container", "stop", "--time", "1", ro.name)
	probe(false, 40, "")
	run(nil, "container", "start", ro.name)
	probe(true, 40, "")
}

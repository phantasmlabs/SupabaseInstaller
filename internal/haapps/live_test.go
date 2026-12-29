//go:build integration

package haapps

import (
	"context"
	"crypto/sha256"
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

// With only writer-b reachable, a successful REST request exercises the
// multi-host TLS connection. All containers use an isolated internal network.
func TestLiveApps(t *testing.T) {
	runLiveApps(t, false)
}

func TestLivePostgRESTPool(t *testing.T) {
	runLiveApps(t, true)
}

func runLiveApps(t *testing.T, poolTest bool) {
	if os.Getenv("HA_APPS_LIVE") != "1" {
		t.Skip("set HA_APPS_LIVE=1 to use local Docker images")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	q := request(t)
	if poolTest {
		q.Pool = 8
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
	pg := launch([]string{"LAB_PASS=" + q.Password}, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "writer-b", "--tmpfs", "/tmp:mode=1777", "--user", "root", "--entrypoint", "/bin/sh", "--mount", "type=bind,src="+dir+",dst=/cert,readonly", "-e", "LAB_PASS", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", `
cp /cert/pg-server.* /tmp/
chmod 0600 /tmp/pg-server.*
chown postgres /tmp/pg-server.*
su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U postgres
echo "hostssl postgres authenticator samenet scram-sha-256" >>/tmp/lab/pg_hba.conf
su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/pg-server.crt -c ssl_key_file=/tmp/pg-server.key" -w start
psql -h /tmp -U postgres -v ON_ERROR_STOP=1 <<'SQL'
\getenv pw LAB_PASS
CREATE ROLE anon NOLOGIN;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD :'pw';
GRANT anon TO authenticator;
SQL
touch /tmp/ready
sleep 150`)
	defer docker(context.Background(), nil, "rm", "-fv", pg)
	if _, err := docker(ctx, nil, "exec", pg, "sh", "-ec", "for i in $(seq 1 30); do test ! -f /tmp/ready || exit 0; sleep 1; done; exit 1"); err != nil {
		t.Fatal("database unavailable", err)
	}
	if poolTest {
		poolSQL(t, ctx, pg, "CREATE FUNCTION hold_slot() RETURNS int LANGUAGE sql AS 'SELECT 1 FROM pg_sleep(3)'")
	}
	stop := q
	stop.Action, stop.DCS.Action, stop.Password, stop.JWTSecret = "stop", "stop", "", ""
	defer func() {
		if err := r.Apply(context.Background(), stop); err != nil {
			t.Error("cleanup", err)
		}
	}()
	for step, action := range []string{"probe", "start", "start", "check", "stop", "stop"} {
		current := q
		current.Action = action
		if action != "start" {
			current.Password, current.JWTSecret = "", ""
		}
		if action == "stop" {
			current = stop
		}
		if err := r.Apply(ctx, current); err != nil {
			t.Fatal(action, err)
		}
		if step == 1 {
			if poolTest {
				verifyPoolDemand(t, ctx, pg, scope)
				return
			}
			// Simulate a pre-upgrade instance before the second start.
			m := r.member(current, "rest", 1)
			id, err := m.lookup(ctx, docker)
			if err != nil || id == "" {
				t.Fatal("lookup legacy container", err)
			}
			if _, err := docker(ctx, nil, "container", "update", "--restart=no", id); err != nil {
				t.Fatal("prepare legacy restart policy", err)
			}
		}
		if action == "check" {
			counts, err := r.Logs(ctx, current)
			if err != nil || !counts.Valid(current.Rest, current.Functions) {
				t.Fatal("private logs", err)
			}
			t.Log("private application log counts", counts)
			verifyPostgRESTRecovery(t, ctx, r, current)
		}
	}

	// Select a single immutable release, then probe it through the private network
	// from a different container without exposing an HTTP port on the host.
	src := []byte(`Deno.serve(async req=>new Response(Deno.env.get("HA_EDGE_JWT_SECRET")?"unexpected verifier":req.method+":"+await req.text()))`)
	if os.Getenv("HA_APPS_MODULES_LIVE") == "1" {
		var err error
		src, err = contracts.PackHAFunction(map[string]string{"index.ts": `import { reply } from "./reply.ts"; Deno.serve(reply)`, "reply.ts": `export async function reply(req:Request){return new Response(Deno.env.get("HA_EDGE_JWT_SECRET")?"unexpected verifier":req.method+":"+await req.text())}`})
		if err != nil {
			t.Fatal(err)
		}
	}
	q.RequireJWT, stop.RequireJWT = true, true
	release := contracts.HAFunctionRelease{Name: "echo", SHA256: fmt.Sprintf("%x", sha256.Sum256(src))}
	stop.Releases = []contracts.HAFunctionRelease{release}
	probe := stop
	probe.Action, probe.DCS.Action = "probe", "check"
	if err := r.Apply(ctx, probe); err != nil {
		t.Fatal("preflight before source delivery", err)
	}
	release.Source = src
	q.Releases = []contracts.HAFunctionRelease{release}
	if err := r.Apply(ctx, q); err != nil {
		t.Fatal("worker launch", err)
	}
	probe.Action = "check"
	if err := r.Apply(ctx, probe); err != nil {
		t.Fatal("source-free check", err)
	}
	// Only the disposable test client can mint tokens for this isolated fixture.
	const client = `
 const crypto=require("node:crypto")
 const now=Math.floor(Date.now()/1000)
 const enc=v=>Buffer.from(JSON.stringify(v)).toString("base64url")
 function token(delta={},header={},key=process.env.TEST_SIGNING_KEY){
  const h=enc({alg:"HS256",typ:"JWT",...header})
  const b=enc({iat:now-10,exp:now+600,iss:"supabase-manager",role:"anon",...delta})
  return "Bearer "+h+"."+b+"."+crypto.createHmac("sha256",key).update(h+"."+b).digest("base64url")
 }
 const headers={Authorization:token()};
 `
	clientEnv := []string{"TEST_SIGNING_KEY=" + q.JWTSecret}
	const invoke = client + `(async()=>{
 const root="http://functions-a-1:9000"
 const echo=await fetch(root+"/echo/subpath",{method:"POST",headers,body:"private-sample"})
 if(echo.status!==200 || await echo.text()!=="POST:private-sample"){console.log(echo.status);process.exit(1)}
 for(const t of [token({role:"service_role"}),token({role:"authenticated",aud:"authenticated",sub:"example-user"})]){
  if((await fetch(root+"/echo",{headers:{Authorization:t}})).status!==200)process.exit(1)
 }
 const invalid=["", "Bearer not-a-token",token({},{},"another-key"),token({exp:now-1}),token({exp:undefined}),
  token({nbf:now+30}),token({iat:now+30}),token({role:"postgres"}),token({role:"authenticated"}),
  token({iss:"other"}),token({},{alg:"none"}),token({},{crit:["b64"]}),token({exp:"later"}),token({nbf:null})]
 for(const auth of invalid){
  const r=await fetch(root+"/echo",{headers:auth?{Authorization:auth}:{}})
  if(r.status!==401 || r.headers.get("www-authenticate")!=="Bearer")process.exit(1)
 }
 for(const path of ["/unknown","/main","/echo%2Fother"]){
 if((await fetch(root+path)).status!==404)process.exit(1)
 }
 })().catch(()=>process.exit(1))`
	if out, err := docker(ctx, clientEnv, "run", "--rm", "--pull=never", "--network", scope, "--env", "TEST_SIGNING_KEY", "--entrypoint", "node", probeImage, "-e", invoke); err != nil {
		t.Fatal("invoke private worker", err, string(out))
	}
	if os.Getenv("HA_APPS_GATEWAY_LIVE") == "1" {
		w := q.DCS.Workspace
		cfg, err := haappgateway.Render([]contracts.HAApp{{ID: q.ID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, ServerID: w.ServerID, DCSID: q.DCS.ID, WorkspaceID: w.ID, SystemID: q.SystemID, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, State: "running", Rest: q.Rest, Functions: q.Functions}})
		if err != nil {
			t.Fatal(err)
		}
		gateway := launch(nil, "run", "-d", "--pull=never", "--network", scope, "--network-alias", "gateway", "--read-only", "--cap-drop=ALL", "--entrypoint", "/usr/local/bin/envoy", "envoyproxy/envoy:v1.39.6", "--concurrency", "1", "--config-yaml", string(cfg))
		defer docker(context.Background(), nil, "rm", "-fv", gateway)
		const viaGateway = client + `(async()=>{
 for(let i=0;i<30;i++){
  try{
   const read=await fetch("http://gateway:8080/rest/v1/")
   const health=await fetch("http://gateway:8080/functions/v1/health")
   if(read.ok && (await read.json()).swagger && health.ok && await health.text()==="ok"){
    const unauthorized=await fetch("http://gateway:8080/functions/v1/echo/subpath")
    if(unauthorized.status!==401)process.exit(1)
    const echo=await fetch("http://gateway:8080/functions/v1/echo/subpath",{method:"POST",headers,body:"gateway-sample"})
    if(echo.ok && await echo.text()==="POST:gateway-sample")return
   }
  }catch{}
  await new Promise(r=>setTimeout(r,500))
 }
 process.exit(1)
 })()`
		if _, err := docker(ctx, clientEnv, "run", "--rm", "--pull=never", "--network", scope, "--env", "TEST_SIGNING_KEY", "--entrypoint", "node", probeImage, "-e", viaGateway); err != nil {
			t.Fatal("private gateway failed", err)
		}
	}
	selected, err := r.provisionFunctions(probe)
	if err != nil {
		t.Fatal("select staged function", err)
	}
	if err := os.Remove(selected.member(q, "functions", 1).mounts[0].Source); err != nil {
		t.Fatal(err)
	}
	if err := r.Apply(ctx, probe); err == nil {
		t.Fatal("check accepted missing source")
	}
	if err := r.Apply(ctx, stop); err != nil {
		t.Fatal("cleanup without source", err)
	}
}

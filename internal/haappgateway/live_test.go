//go:build integration

package haappgateway

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

// The backend still serves ordinary requests when its readiness probe fails.
// This distinguishes active health exclusion from connection failure.
const backend = `
const http=require("node:http")
const seat=process.argv[1]
const fs=require("node:fs")
for(const [port,probe] of [[3000,"/"],[9000,"/health"]]){
  http.createServer((req,res)=>{
    if(req.url==="/sample" || req.url==="/slowsample"){
      setTimeout(()=>res.end(seat),req.url==="/sample" ? 6 : 85)
      return
    }
    if(req.url==="/long"){
      res.write("started")
      setTimeout(()=>res.end("-finished"),7000)
      return
    }
    if(req.url===probe && fs.existsSync("/tmp/down-"+port)) res.statusCode=503
    res.end(seat+" "+req.method+" "+req.url)
  }).listen(port,"0.0.0.0")
}
`

const checkRoutes = `
const [expected,functions]=process.argv.slice(1)
const path="/rest/v1/items?id=eq.1"
async function check(route,code,want){
  const r=await fetch("http://managed-gateway:8080"+route,{signal:AbortSignal.timeout(1500)})
  const text=await r.text()
  if(r.status!==code || (want && !text.endsWith(" GET "+want))) throw Error(r.status+" "+text)
  return text.split(" ")[0]
}
async function run(){
  const until=Date.now()+20000
  let error
  while(Date.now()<until){
    try {
      const seen=new Set(),edges=new Set()
      for(let i=0;i<6;i++){
        if(expected)seen.add(await check(path,200,"/items?id=eq.1"))
        else await check(path,503)
        edges.add(await check("/functions/v1/health",200,"/health"))
      }
      if([...seen].sort().join(",")!==expected || [...edges].sort().join(",")!==functions)
        throw Error("unexpected routing "+[...seen]+" / "+[...edges])
      await check("/other",404)
      return
    }catch(e){error=e;await new Promise(r=>setTimeout(r,300))}
  }
  throw error
}
run().catch(e=>{console.error(e);process.exitCode=1})
`

func liveBackends(t *testing.T) (context.Context, contracts.HAGatewayRequest, func(...string) string, []string) {
	t.Helper()
	if os.Getenv("HA_APP_GATEWAY_LIVE") != "1" {
		t.Skip("set HA_APP_GATEWAY_LIVE=1 for isolated Docker test")
	}
	q := gatewayRequest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	cleanup := func(args ...string) {
		t.Cleanup(func() {
			stop, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if out, err := exec.CommandContext(stop, "docker", args...).CombinedOutput(); err != nil {
				t.Errorf("cleanup: %v: %s", err, out)
			}
		})
	}
	name := q.App.DCS.Workspace.Scope
	network := docker("network", "create", "--internal", name)
	cleanup("network", "rm", network)
	start := func(args ...string) string {
		t.Helper()
		base := []string{"run", "--detach", "--pull=never", "--network", network, "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev,size=8m,mode=1777", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", "65534:65534"}
		id := docker(append(base, args...)...)
		cleanup("rm", "-f", id)
		return id
	}
	var ids []string
	for _, seat := range []string{"a-1", "c-1", "c-2"} {
		args := []string{"--network-alias", "rest-" + seat}
		if seat != "c-2" {
			args = append(args, "--network-alias", "functions-"+seat, "--network-alias", "rest-ro-"+seat)
		}
		ids = append(ids, start(append(args, "--entrypoint", "node", "supabase/postgres-meta:v0.100.1", "-e", backend, seat)...))
	}
	return ctx, q, docker, ids
}

func TestLiveManagedGateway(t *testing.T) {
	ctx, q, docker, ids := liveBackends(t)
	r := Runner{}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := r.Apply(ctx, stopping(q)); err != nil {
			t.Error("gateway cleanup", err)
		}
	})
	for _, action := range []string{"probe", "start", "start", "check"} {
		q.Action = action
		if err := r.Apply(ctx, q); err != nil {
			t.Fatal(action, err)
		}
	}
	check := func(rest, edge string) {
		t.Helper()
		docker("exec", ids[0], "node", "-e", checkRoutes, rest, edge)
	}
	check("a-1,c-1,c-2", "a-1,c-1")
	docker("exec", ids[0], "touch", "/tmp/down-3000")
	docker("exec", ids[1], "touch", "/tmp/down-9000")
	check("c-1,c-2", "a-1")
	for _, id := range ids[1:] {
		docker("exec", id, "touch", "/tmp/down-3000")
	}
	check("", "a-1")
	failed, done := context.WithTimeout(ctx, 2*time.Second)
	defer done()
	if err := r.Apply(failed, q); err == nil {
		t.Fatal("unhealthy gateway verified")
	}
	docker("exec", ids[1], "rm", "/tmp/down-3000", "/tmp/down-9000")
	check("c-1", "a-1,c-1")
	if err := r.Apply(ctx, q); err != nil {
		t.Fatal("recovery", err)
	}
	for i := 0; i < 2; i++ {
		if err := r.Apply(ctx, stopping(q)); err != nil {
			t.Fatal("stop", err)
		}
	}
	if err := r.Apply(ctx, q); err == nil {
		t.Fatal("verified removed gateway")
	}
}

// Resolve again from a fresh client after removal. Docker DNS membership
// does not imply failover of cached addresses or existing connections.
const verifyEndpoints = `
const dns=require("node:dns/promises")
const hosts=process.argv.slice(1)
async function verify(){
  const addresses=[]
  for(const host of hosts){
    const ips=await dns.resolve4(host)
    if(ips.length!==1)throw Error("ambiguous seat: "+host)
    addresses.push(ips[0])
  }
  const shared=await dns.resolve4("managed-gateway")
  if(new Set(addresses).size!==hosts.length || shared.sort().join()!=addresses.sort().join())
    throw Error("unexpected shared DNS membership")
  for(const host of [...hosts,"managed-gateway"]){
    for(const [path,tail] of [["/rest/v1/items"," GET /items"],["/functions/v1/health"," GET /health"]]){
      const response=await fetch("http://"+host+":8080"+path,{signal:AbortSignal.timeout(2000)})
      if(!response.ok || !(await response.text()).endsWith(tail))throw Error("route failed: "+host+path)
    }
  }
}
async function run(){
  for(let attempt=0;;attempt++){
    try{await verify();return}
    catch(e){if(attempt>=15)throw e;await new Promise(r=>setTimeout(r,250))}
  }
}
run().catch(e=>{console.error(e);process.exitCode=1})
`

func TestLiveManagedGatewayPerSeat(t *testing.T) {
	ctx, a, docker, ids := liveBackends(t)
	a.PerSeat = true
	c := gatewayOnC(t, a)
	r := Runner{}
	for _, q := range []contracts.HAGatewayRequest{a, c} {
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := r.Apply(cleanup, stopping(q)); err != nil {
				t.Error("seat cleanup", err)
			}
		})
		if err := r.Apply(ctx, q); err != nil {
			t.Fatal("start", q.App.DCS.Workspace.Seat, err)
		}
	}
	check := func(hosts ...string) {
		t.Helper()
		docker(append([]string{"exec", ids[0], "node", "-e", verifyEndpoints}, hosts...)...)
	}
	check("managed-gateway-a", "managed-gateway-c")
	for range 2 {
		if err := r.Apply(ctx, stopping(a)); err != nil {
			t.Fatal("stop A", err)
		}
	}
	a.Action, c.Action = "check", "check"
	if r.Apply(ctx, a) == nil || r.Apply(ctx, c) != nil {
		t.Fatal("gateway receipts were not independent")
	}
	check("managed-gateway-c")
}

func TestLiveGatewayDrain(t *testing.T) {
	ctx, q, docker, ids := liveBackends(t)
	q.PerSeat = true
	r := Runner{}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if err := r.Apply(cleanup, stopping(q)); err != nil {
			t.Error("drain cleanup", err)
		}
	})
	if err := r.Apply(ctx, q); err != nil {
		t.Fatal("start", err)
	}
	const client = `
const http=require("node:http")
http.get("http://managed-gateway-a:8080/rest/v1/long", {agent:false}, res=>{
 let text=""
 res.on("data",chunk=>{
  text+=chunk
  if(text==="started")console.log("started")
 })
 res.on("end",()=>{
  if(text!=="started-finished")process.exit(2)
  console.log("finished")
 })
 res.on("aborted",()=>process.exit(3))
})`
	cmd := exec.CommandContext(ctx, "docker", "exec", ids[0], "node", "-e", client)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	}()
	scan := bufio.NewScanner(out)
	if !scan.Scan() || scan.Text() != "started" {
		t.Fatal("request never reached gateway")
	}
	early, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if r.Apply(early, stopping(q)) == nil || early.Err() == nil {
		t.Fatal("expected timeout with long request in progress")
	}
	// Check the private DNS entry still resolves. The process must not be
	// removed on timeout, and neither port may accept a new client.
	docker("exec", ids[1], "node", "-e", `
const net=require("node:net")
for (const port of [8080,9901]){
 const c=net.connect({host:"managed-gateway-a",port})
 c.on("connect",()=>process.exit(1))
 c.on("error",e=>{if(e.code!=="ECONNREFUSED")process.exit(2)})
 c.setTimeout(2000,()=>process.exit(3))
}`)
	if err := r.Apply(ctx, stopping(q)); err != nil {
		t.Fatal("retry drain", err)
	}
	if !scan.Scan() || scan.Text() != "finished" || cmd.Wait() != nil {
		t.Fatal("in-flight response was interrupted")
	}
	t.Log("in-flight response completed, new requests refused, timeout retained gateway for retry")
}

// Local gateways must never use another seat, even if its backends are healthy.
func TestLiveLocalGateways(t *testing.T) {
	ctx, a, docker, ids := liveBackends(t)
	a.PerSeat = true
	c := gatewayOnC(t, a)
	a.Apps = a.Apps[:1]
	c.Apps = c.Apps[1:]
	r := Runner{}
	for _, q := range []contracts.HAGatewayRequest{a, c} {
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := r.Apply(cleanup, stopping(q)); err != nil {
				t.Error(err)
			}
		})
		if err := r.Apply(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	check := func(seat string) {
		t.Helper()
		docker("exec", ids[1], "node", "-e", `const seat=process.argv[1]; (async()=>{
 for(const path of ["/rest/v1/items","/functions/v1/health"]){
 for(let i=0;i<4;i++){
 const res=await fetch("http://managed-gateway-"+seat+":8080"+path,{signal:AbortSignal.timeout(2500)})
 if(!res.ok||!(await res.text()).startsWith(seat+"-"))throw Error("unexpected route")
 }
 }
 })().catch(e=>{console.error(e);process.exitCode=1})`, seat)
	}
	check("a")
	check("c")
	if err := r.Apply(ctx, stopping(a)); err != nil {
		t.Fatal(err)
	}
	docker("stop", "--time", "1", ids[0])
	check("c")
	docker("start", ids[0])
	if err := r.Apply(ctx, a); err != nil {
		t.Fatal(err)
	}
	check("a")
	check("c")
}

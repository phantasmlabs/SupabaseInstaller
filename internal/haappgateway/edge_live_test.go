//go:build integration

package haappgateway

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestLivePrivateEdge(t *testing.T) {
	if os.Getenv("HA_EDGE_LIVE") != "1" {
		t.Skip("requires isolated Docker fixtures")
	}
	ctx, a, docker, clients := liveBackends(t)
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
	const image = "supabase/postgres-meta:v0.100.1"
	exe := filepath.Join(t.TempDir(), "ha-edge")
	build := exec.CommandContext(ctx, "go", "build", "-o", exe, "../../apps/haedge")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0", "GOARCH="+docker("image", "inspect", "--format", "{{.Architecture}}", image))
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	w := a.App.DCS.Workspace
	startEdge := func(alias string) string {
		id := docker("create", "--pull=never", "--network-alias", alias, "--network", w.Scope, "--read-only", "--mount", "type=bind,source="+exe+",target=/ha-edge,readonly", "--tmpfs", "/tmp:rw,nosuid,nodev,size=8m,mode=1777", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", "65534:65534", "-e", "HA_EDGE_DIR=/tmp/state", "-e", "HA_EDGE_SERVER="+w.ServerID, "-e", "HA_EDGE_SEATS=AC", "--entrypoint", "sh", image, "-c", "mkdir -m 700 /tmp/state && exec /ha-edge")
		t.Cleanup(func() {
			if err := exec.Command("docker", "rm", "-f", id).Run(); err != nil {
				t.Error(err)
			}
		})

		docker("start", id)
		docker("exec", id, "sh", "-ec", "for i in 1 2 3 4 5 6 7 8; do /ha-edge -ready && exit 0; sleep 1; done; exit 1")
		return id
	}
	id := startEdge("edge-one")
	startEdge("edge-two")
	docker("exec", id, "node", "-e", `
const net=require("node:net"),readline=require("node:readline")
const Server=process.env.HA_EDGE_SERVER
const s=net.connect("/tmp/state/"+Server+".sock")
const replies=readline.createInterface({input:s})[Symbol.asyncIterator]()
async function send(Action,Seat=""){
 s.write(JSON.stringify({Server,Seats:"AC",Action,Seat})+String.fromCharCode(10))
 const line=await replies.next()
 if(line.done||!JSON.parse(line.value).OK)throw Error("unconfirmed "+Action)
}
async function check(letters){
 for(const seat of letters){
 const r=await fetch("http://127.0.0.1:8080/rest/v1/items",{signal:AbortSignal.timeout(4000)})
 if(!r.ok||!(await r.text()).startsWith(seat+"-"))throw Error("wrong seat "+seat)
 }
}
;(async()=>{await send("open");await check("ac");await send("hold","A");await check("ccc");await send("release","A");await check("ac");s.end()})().catch(e=>{console.error(e);process.exit(1)})`)

	// Both independent upstreams must exclude a failed gateway, fail closed
	// on total loss, and re-admit recovered routes without a control command.
	wait := func(host, expected string) {
		t.Helper()
		docker("exec", clients[1], "node", "-e", `
const [host,expected]=process.argv.slice(1)
const base="http://"+host+":8080"
const get=path=>fetch(base+path,{signal:AbortSignal.timeout(1200)})
;(async()=>{
 const end=Date.now()+18000
 while(Date.now()<end){
 try{
 const ready=await get("/readyz")
 if(ready.status===(expected ? 200 : 503)){
 let seats=new Set(),valid=true
 for(let i=0;i<4;i++){
 const res=await get("/rest/v1/items")
 const body=await res.text()
 if(expected){
 if(!res.ok||!expected.includes(body[0])){valid=false;break}
 seats.add(body[0])
 }else if(res.status!==503){valid=false;break}
 }
 if(valid&&seats.size===expected.length)return
 }
 }catch{}
 await new Promise(r=>setTimeout(r,250))
 }
 throw Error("upstream did not converge: "+host+" "+expected)
})().catch(e=>{console.error(e);process.exitCode=1})`, host, expected)
	}
	wait("edge-two", "ac")
	if err := r.Apply(ctx, stopping(a)); err != nil {
		t.Fatal(err)
	}
	wait("edge-one", "c")
	wait("edge-two", "c")
	if err := r.Apply(ctx, stopping(c)); err != nil {
		t.Fatal(err)
	}
	wait("edge-one", "")
	wait("edge-two", "")
	docker("exec", id, "sh", "-ec", "if /ha-edge -ready; then exit 1; fi")
	for _, q := range []contracts.HAGatewayRequest{a, c} {
		if err := r.Apply(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	wait("edge-one", "ac")
	docker("exec", id, "/ha-edge", "-ready")
	docker("stop", "--time", "1", id)
	wait("edge-two", "ac")
}

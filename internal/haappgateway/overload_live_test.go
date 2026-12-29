//go:build integration

package haappgateway

import (
	"context"
	"testing"
	"time"
)

func TestLiveRESTOverloadRecovery(t *testing.T) {
	ctx, q, docker, ids := liveBackends(t)
	r := Runner{}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := r.Apply(ctx, stopping(q)); err != nil {
			t.Error(err)
		}
	})
	if err := r.Apply(ctx, q); err != nil {
		t.Fatal(err)
	}
	docker("exec", ids[0], "node", "-e", checkRoutes, "a-1,c-1,c-2", "a-1,c-1")
	t.Log(docker("exec", ids[0], "node", "-e", `
const http=require("node:http");
const start=Date.now();
const send=()=>new Promise((resolve,reject)=>{
  http.get("http://managed-gateway:8080/rest/v1/long",{agent:false,signal:AbortSignal.timeout(20000)},res=>{
    const ms=Date.now()-start;
    res.resume();
    res.on("end",()=>resolve({code:res.statusCode,ms}));
  }).on("error",reject)
});
(async()=>{
 const results=await Promise.all(Array.from({length:120},send));
 const ok=results.filter(x=>x.code===200);
 const shed=results.filter(x=>x.code===503&&x.ms<2000);
 console.log({admitted:ok.length,fast503:shed.length,slowest503ms:Math.max(...shed.map(x=>x.ms))});
 if(!ok.length||ok.length>48||ok.length+shed.length!==120) throw Error("unexpected admission or slow fallback");
})().catch(e=>{console.error(e);process.exitCode=1})`))
	docker("exec", ids[0], "node", "-e", checkRoutes, "a-1,c-1,c-2", "a-1,c-1")
}

// A single sequential client changes the upstream latency without generating
// concurrent load. Observe the controller through the managed loopback admin.
func TestLiveAdaptiveReadAdmission(t *testing.T) {
	ctx, q, docker, ids := liveBackends(t)
	q.PerSeat = true
	r := Runner{ReadReplicas: true}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := r.Apply(ctx, stopping(q)); err != nil {
			t.Error(err)
		}
	})
	if err := r.Apply(ctx, q); err != nil {
		t.Fatal(err)
	}
	docker("exec", ids[0], "node", "-e", checkRoutes, "a-1,c-1,c-2", "a-1,c-1")
	g, err := r.plan(q)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(docker("run", "--rm", "--pull=never", "--network", "container:"+g.name, "--read-only", "--cap-drop=ALL", "--user", user, "--entrypoint", "node", "supabase/postgres-meta:v0.100.1", "-e", `
async function sample(method, path) {
 const r=await fetch("http://127.0.0.1:8080/rest/v1/"+path,{
   headers:{"x-sbi-read-consistency":"eventual"},method,signal:AbortSignal.timeout(2000)})
 await r.text()
 if(!r.ok)throw Error(method+" "+r.status)
}
async function stat(name) {
 const r=await fetch("http://127.0.0.1:9901/stats?format=json&filter=adaptive_concurrency")
 return (await r.json()).stats.find(s=>s.name.endsWith("."+name)).value
}
async function until(path,predicate){
 for(let i=0;i<35;i++){
  for(let j=0;j<(path==="sample"?12:2);j++)await sample("GET",path)
  const limit=await stat("concurrency_limit")
  if(limit<44 || limit>56)throw Error("out of bounds: "+limit)
  if(predicate(limit))return limit
 }
 throw Error("no change after "+path)
}
(async()=>{
 for(let i=0;i<105;i++)await sample("POST","items")
 if(await stat("min_rtt_calculation_active")!==1)throw Error("writer affected reader samples")
 const normal=await until("sample",n=>n>=52)
 const slow=await until("slowsample",n=>n<normal)
 const recovered=await until("sample",n=>n>slow)
 console.log({normal,slow,recovered})
})().catch(e=>{console.error(e);process.exitCode=1})
`))
}

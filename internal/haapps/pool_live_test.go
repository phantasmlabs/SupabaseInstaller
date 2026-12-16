//go:build integration

package haapps

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

func poolSQL(t *testing.T, ctx context.Context, pg, sql string) string {
	t.Helper()
	out, err := docker(ctx, nil, "exec", pg, "psql", "-h", "/tmp", "-U", "postgres", "-Atc", sql)
	if err != nil {
		t.Fatalf("pool observation: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func verifyPoolDemand(t *testing.T, ctx context.Context, pg, scope string) {
	// The separate LISTEN connection persists across pool recycling.
	count := func() int {
		v := poolSQL(t, ctx, pg, "SELECT count(*) FROM pg_stat_activity WHERE usename='authenticator' AND query NOT ILIKE '%LISTEN%'")
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatal(v)
		}
		return n
	}
	requests := func(n int) {
		// The SQL hold exceeds the acquisition timeout. Queued requests
		// should expire without cancelling any of the eight admitted RPCs.
		out, err := docker(ctx, nil, "run", "--rm", "--pull=never", "--network", scope,
			"--entrypoint", "node", probeImage, "-e", `
const n=Number(process.argv[1]);
Promise.all(Array.from({length:n},async()=>{
 const res=await fetch('http://rest-a-1:3000/rpc/hold_slot',{method:'POST',headers:{'content-type':'application/json'},body:'{}'});
 const value=await res.json();
 if(res.status===200&&value===1)return true;
 if(res.status===504&&value.code==='PGRST003')return false;
 throw Error(JSON.stringify([res.status,value]));
})).then(results=>{
 if(results.filter(Boolean).length!==Math.min(n,8))throw Error(JSON.stringify(results));
}).catch(e=>{console.log(e);process.exitCode=1});`, strconv.Itoa(n))
		if err != nil {
			t.Fatalf("RPC burst: %v %s", err, out)
		}
	}
	before := count()
	requests(16)
	peak := count()
	if before >= peak || peak != 8 {
		t.Fatalf("pool growth from %d to %d", before, peak)
	}
	// Pool idle expiry can be lazy. Exercise the next acquisition after
	// max-idletime rather than assuming a background sweeper runs at 15s.
	pids := func() string {
		return poolSQL(t, ctx, pg, "SELECT string_agg(pid::text, ',' ORDER BY pid) FROM pg_stat_activity WHERE usename='authenticator' AND query NOT ILIKE '%LISTEN%'")
	}
	initial := pids()
	t.Log("peak", initial)
	time.Sleep(17 * time.Second)
	t.Log("idle", pids())
	requests(1)
	after := pids()
	t.Log("reacquired", after)
	if got := count(); got > 8 || got < 1 || initial == after {
		t.Fatalf("expected replacement of idle connection, got %d", got)
	}
	t.Logf("pool size: %d -> %d -> renewal after idle and reacquisition", before, peak)
}

package haapp

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestGatewayProbeInventory(t *testing.T) {
	project := "sbi-replicas-" + strings.Repeat("b", 32)
	net := strings.Repeat("f", 64)
	for _, replace := range []bool{false, true} {
		probed := false
		run := func(_ context.Context, args ...string) ([]byte, error) {
			if args[0] == "network" {
				return fmt.Appendf(nil, `{"Id":%q,"Name":%q,"Driver":"bridge","Internal":true,"Labels":{"com.docker.compose.project":%q,"com.docker.compose.network":"default"}}`, net, project+"_default", project), nil
			}
			if args[0] == "run" {
				if !slices.Contains(args, net) || !slices.Contains(args, "--pull=never") || args[len(args)-1] != `{"functions":["10.0.0.2"],"rest":[]}` {
					t.Fatal("wrong gateway probe targets")
				}
				probed = true
				return []byte("covered"), nil
			}
			if args[1] == "ls" {
				if !slices.Contains(args, "status=running") {
					t.Fatal("did not filter paused containers")
				}
				if slices.Contains(args, "label=com.docker.compose.service=rest") {
					return nil, nil
				}
				if replace && probed {
					return []byte(strings.Repeat("d", 64)), nil
				}
				return []byte(strings.Repeat("c", 64)), nil
			}
			return fmt.Appendf(nil, `%s running {%q:{"NetworkID":%q,"IPAddress":"10.0.0.2"}}`, args[len(args)-1], project+"_default", net), nil
		}
		if err := probeGateway(t.Context(), project, 0, 1, run); (err != nil) != replace || !probed {
			t.Fatal("wrong gateway result", err)
		}
	}
	if probeGateway(t.Context(), project, 0, 0, nil) == nil {
		t.Fatal("empty gateway accepted")
	}
}

func TestGatewayProbeClient(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	const mock = `
const scenario=process.argv[2];
const realTimer=setTimeout;
global.setTimeout=(fn,ms)=>ms===400?queueMicrotask(fn):realTimer(fn,ms);
let rest=0,fn=0,unknown=0;
global.fetch=async(url,opts)=>{
 if(!url.startsWith('http://lab-gateway:8080/')||opts.redirect!=='error')throw Error();
 const path=new URL(url).pathname;
 let status=200,upstream=null;
 if(path==='/not-a-route'){unknown++;status=scenario==='open'?200:404}
 else if(path==='/rest/'){
  rest++;
  if(scenario==='down'||scenario==='leak'){status=scenario==='leak'?200:503}
  else if(scenario==='converge'&&rest===1)status=503;
  else upstream=scenario==='foreign'?'10.0.0.5:3000':(scenario==='stuck'||rest%2===1)?'10.0.0.2:3000':'10.0.0.3:3000';
 } else if(path==='/functions/health'){fn++;upstream='10.0.0.4:9000'}
 else throw Error();
 return {status, arrayBuffer:async()=>{},headers:{get:k=>k==='x-lab-upstream'?upstream:null}};
};
process.on('exit',code=>{
 if(!code&&(fn!==2||!unknown||rest!==(scenario==='down'?2:scenario==='converge'?5:4)))process.exitCode=2;
});
`
	for _, scenario := range []string{"healthy", "down", "converge", "open", "leak", "stuck", "foreign"} {
		raw := `{"rest":["10.0.0.2","10.0.0.3"],"functions":["10.0.0.4"]}`
		if scenario == "down" || scenario == "leak" {
			raw = `{"rest":[],"functions":["10.0.0.4"]}`
		}
		out, err := exec.CommandContext(t.Context(), node, "-e", mock+gatewayProbeClient, raw, scenario).CombinedOutput()
		want := scenario == "healthy" || scenario == "down" || scenario == "converge"
		if (err == nil) != want || want && strings.TrimSpace(string(out)) != "covered" {
			t.Fatalf("%s: %s %v", scenario, out, err)
		}
	}
}

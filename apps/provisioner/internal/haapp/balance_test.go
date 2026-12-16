package haapp

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestBalanceRejectsUnverifiedInventory(t *testing.T) {
	project := "sbi-replicas-" + strings.Repeat("a", 32)
	network := strings.Repeat("e", 64)
	for _, scenario := range []string{"valid", "untrusted", "missing", "substitution", "overlap", "stopped", "partial", "malformed", "reattach"} {
		t.Run(scenario, func(t *testing.T) {
			probed := false
			run := func(_ context.Context, args ...string) ([]byte, error) {
				if args[0] == "run" {
					if !slices.Contains(args, "--pull=never") || !slices.Contains(args, network) || args[len(args)-1] != `{"functions":["10.0.0.3"],"rest":["10.0.0.2"]}` {
						t.Fatal("wrong probe target")
					}
					probed = true
					if scenario == "partial" {
						return []byte("incomplete"), nil
					}
					return []byte("covered\n"), nil
				}
				if args[0] == "network" {
					return fmt.Appendf(nil, `{"Id":%q,"Name":%q,"Driver":"bridge","Internal":%v,"Labels":{"com.docker.compose.project":%q,"com.docker.compose.network":"default"}}`, network, project+"_default", scenario != "untrusted", project), nil
				}
				if args[1] == "ls" {
					if scenario == "missing" {
						return nil, nil
					}
					if scenario == "malformed" {
						return []byte("abc"), nil
					}
					id := "1"
					if slices.Contains(args, "label=com.docker.compose.service=functions") {
						id = "2"
					}
					if probed && scenario == "substitution" && id == "1" {
						id = "3"
					}
					return []byte(strings.Repeat(id, 64)), nil
				}
				id := args[len(args)-1]
				ip := "10.0.0.2"
				if id[0] == '2' && scenario != "overlap" {
					ip = "10.0.0.3"
				}
				state := "running"
				if scenario == "stopped" {
					state = "exited"
				}
				n := network
				if scenario == "reattach" {
					n = strings.Repeat("b", 64)
				}
				return fmt.Appendf(nil, `%s %s {%q:{"NetworkID":%q,"IPAddress":%q}}`, id, state, project+"_default", n, ip), nil
			}
			err := checkBalance(t.Context(), project, 1, 1, run)
			if (err == nil) != (scenario == "valid") {
				t.Fatal("unexpected coverage result", err)
			}
			if probed != (scenario == "valid" || scenario == "substitution" || scenario == "partial") {
				t.Fatal("unexpected probe invocation")
			}
		})
	}
	for _, tc := range []struct {
		project string
		count   int
	}{{"default", 1}, {project, 0}, {project, 101}} {
		if checkBalance(t.Context(), tc.project, tc.count, 1, nil) == nil {
			t.Fatal("invalid input reached Docker")
		}
	}
}

func TestBalanceClientUsesTwoRounds(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	const mock = `
const scenario=process.argv[2], seen={rest:[],functions:[]};
const addresses=JSON.parse(process.argv[1]);
const {EventEmitter}=require('node:events');
require('node:dns').promises.resolve4=async service=>{
 if (scenario==='wrong-dns'||scenario==='changed'&&seen[service].length) return ['10.0.0.8'];
 return addresses[service].slice().reverse();
};
require('node:http').get=(options,fn)=>{
 const service=options.port===3000?'rest':'functions';
 if (options.headers.Host!==service+':'+options.port || options.path!==(service==='rest'?'/':'/health')) throw Error();
 seen[service].push(options.host);
 const res=new EventEmitter();
 res.statusCode=scenario==='bad-response'&&options.host==='10.0.0.4'?503:200;
 res.complete=true;
 res.resume=()=>res.emit('end');
 queueMicrotask(()=>fn(res));
 return {setTimeout(){},on(){}};
};
process.on('exit',code=>{
 if(!code) for(const key in addresses) if(JSON.stringify(seen[key])!==JSON.stringify([...addresses[key],...addresses[key]]))process.exitCode=2;
});
`
	for _, scenario := range []string{"valid", "bad-response", "wrong-dns", "changed"} {
		out, err := exec.CommandContext(t.Context(), node, "-e", mock+balanceClient, `{"rest":["10.0.0.2","10.0.0.3"],"functions":["10.0.0.4"]}`, scenario).CombinedOutput()
		if (err == nil) != (scenario == "valid") || (err == nil && strings.TrimSpace(string(out)) != "covered") {
			t.Fatalf("%s: %v %s", scenario, err, out)
		}
	}
}

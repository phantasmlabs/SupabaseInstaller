package haapp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os/exec"
	"strings"
	"time"
)

var errGatewayCoverage = errors.New("gateway did not confirm every live application replica")

// ProbeGateway exercises the same private listener before, during and after
// a fault. Counts refer to live replicas. An empty service must return 503.
func ProbeGateway(ctx context.Context, project string, rest, functions int) error {
	return probeGateway(ctx, project, rest, functions, func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", args...).Output()
	})
}

func probeGateway(ctx context.Context, project string, rest, functions int, run balanceCommand) error {
	if !balanceProject.MatchString(project) || rest < 0 || rest > 100 || functions < 0 || functions > 100 || rest+functions == 0 || ctx.Err() != nil {
		return errGatewayCoverage
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	counts := map[string]int{"rest": rest, "functions": functions}
	before, err := replicaInventory(ctx, project, counts, run, true)
	if err != nil {
		return errGatewayCoverage
	}
	raw, err := json.Marshal(before.Hosts)
	if err != nil {
		return errGatewayCoverage
	}
	out, err := run(ctx, "run", "--rm", "--pull=never", "--network", before.Network, "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--entrypoint", "node", "supabase/postgres-meta:v0.100.1", "-e", gatewayProbeClient, string(raw))
	if err != nil || strings.TrimSpace(string(out)) != "covered" {
		return errGatewayCoverage
	}
	after, err := replicaInventory(ctx, project, counts, run, true)
	if err != nil || ctx.Err() != nil || before.Network != after.Network || !maps.Equal(before.Containers, after.Containers) {
		return errGatewayCoverage
	}
	return nil
}

const gatewayProbeClient = `
const hosts = JSON.parse(process.argv[1]);
const deadline = setTimeout(() => process.exit(1), 35000);
async function request(path, status) {
  const response = await fetch('http://lab-gateway:8080'+path, {
    redirect:'error', signal:AbortSignal.timeout(2000)
  });
  await response.arrayBuffer();
  if (response.status !== status) throw Error();
  return response.headers.get('x-lab-upstream');
}
async function pass(path, addresses, port) {
  if (!addresses.length) {
    if (await request(path,503)) throw Error();
    return;
  }
  const missing = new Set(addresses.map(ip=>ip+':'+port));
  for (const _ of addresses)
    if (!missing.delete(await request(path,200))) throw Error();
}
async function probe() {
  // Discard the entire sample on any failure during DNS/health convergence.
  for (let attempt=0; attempt<50; ++attempt) {
    try {
      if (await request('/not-a-route',404)) throw Error();
      for(let round=0;round<2;++round) {
        await pass('/rest/',hosts.rest,3000);
        await pass('/functions/health',hosts.functions,9000);
      }
      clearTimeout(deadline);
      console.log('covered');
      return;
    } catch { await new Promise(resolve=>setTimeout(resolve,400)); }
  }
  process.exit(1);
}
probe();
`

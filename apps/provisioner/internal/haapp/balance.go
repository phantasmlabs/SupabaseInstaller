package haapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	balanceProject  = regexp.MustCompile("^sbi-replicas-[0-9a-f]{32}$")
	balanceDockerID = regexp.MustCompile("^[0-9a-f]{64}$")
	errBalance      = errors.New("cannot confirm HA replica coverage")
)

type balanceCommand func(context.Context, ...string) ([]byte, error)
type balanceTargets struct {
	Network    string
	Containers map[string]string
	Hosts      map[string][]string
}

// Balance exercises two client-side round-robin passes. It verifies the
// private Compose DNS and HTTP paths, not the gateway's routing policy.
func Balance(ctx context.Context, project string, rest, functions int) error {
	return checkBalance(ctx, project, rest, functions, func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", args...).Output()
	})
}

func checkBalance(ctx context.Context, project string, rest, functions int, run balanceCommand) error {
	if !balanceProject.MatchString(project) || rest < 1 || rest > 100 || functions < 1 || functions > 100 || ctx.Err() != nil {
		return errBalance
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	counts := map[string]int{"rest": rest, "functions": functions}
	before, err := balanceInventory(ctx, project, counts, run)
	if err != nil {
		return err
	}
	data, err := json.Marshal(before.Hosts)
	if err != nil {
		return errBalance
	}
	out, err := run(ctx, "run", "--rm", "--pull=never", "--network", before.Network, "--user", "65534:65534", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--entrypoint", "node", "supabase/postgres-meta:v0.100.1", "-e", balanceClient, string(data))
	if err != nil || strings.TrimSpace(string(out)) != "covered" {
		return errBalance
	}
	// A replacement using the same IP is not the replica we just tested.
	after, err := balanceInventory(ctx, project, counts, run)
	if err != nil || ctx.Err() != nil || before.Network != after.Network {
		return errBalance
	}
	for id, target := range before.Containers {
		if after.Containers[id] != target {
			return errBalance
		}
	}
	return nil
}

func balanceInventory(ctx context.Context, project string, counts map[string]int, run balanceCommand) (balanceTargets, error) {
	return replicaInventory(ctx, project, counts, run, false)
}

// During a gateway fault drill only live replicas may receive traffic.
// The ordinary application check still requires the entire inventory.
func replicaInventory(ctx context.Context, project string, counts map[string]int, run balanceCommand, liveOnly bool) (balanceTargets, error) {
	var zero balanceTargets
	name := project + "_default"
	raw, err := run(ctx, "network", "inspect", "--format", "{{json .}}", name)
	var network struct {
		ID, Name, Driver string
		Internal         bool
		Labels           map[string]string
	}
	if err != nil || json.Unmarshal(raw, &network) != nil || !balanceDockerID.MatchString(network.ID) || network.Name != name || !network.Internal || network.Driver != "bridge" || network.Labels["com.docker.compose.project"] != project || network.Labels["com.docker.compose.network"] != "default" {
		return zero, errBalance
	}
	group := balanceTargets{network.ID, map[string]string{}, map[string][]string{}}
	seen := map[string]bool{}
	for _, svc := range []string{"rest", "functions"} {
		args := []string{"container", "ls", "--all", "--no-trunc", "--filter", "label=com.docker.compose.project=" + project, "--filter", "label=com.docker.compose.service=" + svc, "--format", "{{.ID}}"}
		if liveOnly {
			args = append(args, "--filter", "status=running")
		}
		raw, err = run(ctx, args...)
		ids := strings.Fields(string(raw))
		if err != nil || len(ids) != counts[svc] {
			return zero, errBalance
		}
		if len(ids) == 0 {
			group.Hosts[svc] = []string{}
			continue
		}
		for _, id := range ids {
			if !balanceDockerID.MatchString(id) {
				return zero, errBalance
			}
		}
		// Ask Docker only for the metadata needed here, never Config.Env.
		args = []string{"container", "inspect", "--format", "{{.Id}} {{.State.Status}} {{json .NetworkSettings.Networks}}"}
		raw, err = run(ctx, append(args, ids...)...)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if err != nil || len(lines) != len(ids) {
			return zero, errBalance
		}
		for i, line := range lines {
			parts := strings.SplitN(line, " ", 3)
			var nets map[string]struct{ NetworkID, IPAddress string }
			if len(parts) != 3 || parts[0] != ids[i] || parts[1] != "running" || json.Unmarshal([]byte(parts[2]), &nets) != nil || len(nets) != 1 || nets[name].NetworkID != network.ID {
				return zero, errBalance
			}
			ip := nets[name].IPAddress
			addr, err := netip.ParseAddr(ip)
			if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() || seen[ip] || group.Containers[ids[i]] != "" {
				return zero, errBalance
			}
			seen[ip] = true
			group.Containers[ids[i]] = svc + "@" + ip
			group.Hosts[svc] = append(group.Hosts[svc], ip)
		}
		slices.Sort(group.Hosts[svc])
	}
	return group, nil
}

const balanceClient = `
const dns = require('node:dns').promises;
const http = require('node:http');
const expected = JSON.parse(process.argv[1]);
const deadline = setTimeout(() => process.exit(1), 35000);
async function discover(service) {
  const actual = (await dns.resolve4(service)).sort();
  if (JSON.stringify(actual) !== JSON.stringify(expected[service])) throw Error();
  return actual;
}
function request(service, host, port, path) {
  return new Promise((resolve, reject) => {
    const req = http.get({host, port, path, agent:false, headers:{Host:service+':'+port}},
      res => {
        res.on('error', reject);
        res.on('end', () => res.complete && res.statusCode >= 200 && res.statusCode < 300 ? resolve() : reject());
        res.resume();
      });
    req.setTimeout(3000, () => req.destroy(Error()));
    req.on('error', reject);
  });
}
async function exercise(service, port, path) {
  const addresses = await discover(service);
  for (let i = 0; i < 2 * addresses.length; ++i)
    await request(service, addresses[i % addresses.length], port, path);
  await discover(service);
}
Promise.all([exercise('rest',3000,'/'), exercise('functions',9000,'/health')])
  .then(() => {clearTimeout(deadline); console.log('covered')}, () => process.exit(1));
`

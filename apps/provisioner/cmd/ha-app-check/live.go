package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/haapp"
)

// The live lab runs only the generated services, never a supplied Compose
// file. A fresh database and a local function replace external dependencies.
const function = `Deno.serve({hostname:"0.0.0.0",port:9000}, req =>
 new Response("ok", {status:new URL(req.url).pathname==="/health"?200:404}))
`
const database = `set -eu
initdb -D /tmp/lab --auth-local=trust --auth-host=scram-sha-256 -U postgres --pwfile=/tmp/pass --no-locale
echo 'host postgres authenticator samenet scram-sha-256' >> /tmp/lab/pg_hba.conf
pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=*" -w start
psql -h /tmp -v ON_ERROR_STOP=1 -U postgres <<'SQL'
\getenv pw LAB_PASS
CREATE ROLE anon NOLOGIN;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD :'pw';
GRANT anon TO authenticator;
CREATE SCHEMA graphql_public;
SQL
touch /tmp/ready
sleep 480
`

func exercise(ctx context.Context, ref compose.ProjectRef, rest, functions int, password string, gateway bool) (result error) {
	if rest < 1 || functions < 1 || rest+functions > 12 {
		return errors.New("live lab supports up to 12 application containers per seat")
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	name := "sbi-replicas-" + hex.EncodeToString(nonce[:])
	network := name + "_default"
	raw, err := os.ReadFile(ref.ComposeFile)
	var doc map[string]any
	if err != nil || yaml.Unmarshal(raw, &doc) != nil {
		return errors.New("cannot read staged configuration")
	}
	doc["networks"] = map[string]any{"default": map[string]any{"external": true, "name": network}}
	services := doc["services"].(map[string]any)
	for _, service := range []string{"rest", "functions"} {
		env := services[service].(map[string]any)["environment"].(map[string]any)
		if service == "rest" {
			env["PGRST_DB_URI"] = "postgres://authenticator:${POSTGRES_PASSWORD}@lab-db:5432/postgres"
		} else {
			env["SUPABASE_DB_URL"] = "postgres://authenticator:${POSTGRES_PASSWORD}@lab-db:5432/postgres"
		}
	}
	raw, err = yaml.Marshal(doc)
	if err != nil || os.WriteFile(ref.ComposeFile, raw, 0600) != nil {
		return errors.New("cannot isolate application configuration")
	}
	main := filepath.Join(ref.Dir, "volumes/functions/main")
	if os.MkdirAll(main, 0755) != nil || os.WriteFile(filepath.Join(main, "index.ts"), []byte(function), 0644) != nil {
		return errors.New("cannot stage lab function")
	}
	runtime, err := haapp.NewRuntime(ref, name, rest, functions)
	if err != nil {
		return err
	}
	run := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "docker", args...).Output()
		return strings.TrimSpace(string(out)), err
	}
	cleanup := func(args ...string) {
		c, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if exec.CommandContext(c, "docker", args...).Run() != nil {
			result = errors.Join(result, fmt.Errorf("cleanup failed for %s (%s)", name, args[0]))
		}
	}
	netID, err := run("network", "create", "--internal", "--label", "com.docker.compose.project="+name, "--label", "com.docker.compose.network=default", network)
	if err != nil {
		return errors.New("cannot create private network")
	}
	defer cleanup("network", "rm", netID)
	cmd := exec.CommandContext(ctx, "docker", "run", "--pull=never", "-d", "--network", network, "--network-alias", "lab-db", "--tmpfs", "/tmp:mode=1777", "--user", "postgres", "--entrypoint", "/bin/sh", "-e", "LAB_PASS", "public.ecr.aws/supabase/postgres:17.6.1.156", "-ec", "umask 077; printf '%s\\n' \"$LAB_PASS\" >/tmp/pass\n"+database)
	cmd.Env = append(os.Environ(), "LAB_PASS="+password)
	out, err := cmd.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || len(id) != 64 {
		return errors.New("temporary PostgreSQL unavailable")
	}
	defer cleanup("rm", "-f", "-v", id)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := run("exec", id, "test", "-f", "/tmp/ready"); err == nil {
			break
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return errors.New("temporary PostgreSQL failed readiness")
		}
		time.Sleep(400 * time.Millisecond)
	}
	defer cleanup("compose", "--project-name", name, "--file", ref.ComposeFile, "--env-file", ref.EnvFile, "--project-directory", ref.Dir, "down", "--volumes")
	if err := runtime.Start(ctx); err != nil {
		return err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		result = errors.Join(result, runtime.Stop(c))
	}()
	if err := checkReplicas(ctx, runtime, name, rest, functions); err != nil {
		return err
	}
	if gateway {
		return exerciseGateway(ctx, runtime, name, rest, functions)
	}
	if rest == 1 && functions == 1 {
		return nil
	}
	// Interrupt just one replica in the disposable lab, then retry the
	// generation. Surviving containers must not be replaced.
	before, err := runtime.IDs(ctx)
	if err != nil {
		return err
	}
	service := "rest"
	if rest == 1 {
		service = "functions"
	}
	if _, err := run("container", "stop", "--time", "10", before[service][0]); err != nil {
		return errors.New("cannot stop lab replica")
	}
	if runtime.Check(ctx) == nil {
		return errors.New("stopped replica reported healthy")
	}
	if err := runtime.Start(ctx); err != nil {
		return err
	}
	after, err := runtime.IDs(ctx)
	if err != nil || !slices.Equal(before["rest"], after["rest"]) || !slices.Equal(before["functions"], after["functions"]) {
		return errors.New("unexpected replica replacement")
	}
	return checkReplicas(ctx, runtime, name, rest, functions)
}

func checkReplicas(ctx context.Context, runtime *haapp.Runtime, name string, rest, functions int) error {
	if err := haapp.Probe(ctx, name, rest, functions); err != nil {
		return err
	}
	if err := haapp.Balance(ctx, name, rest, functions); err != nil {
		return err
	}
	until := time.Now().Add(25 * time.Second)
	for {
		if err := runtime.Check(ctx); err == nil {
			return nil
		} else if time.Now().After(until) || ctx.Err() != nil {
			return err
		}
		if _, err := runtime.IDs(ctx); err != nil {
			return err
		}
		time.Sleep(time.Second)
	}
}

// Dedicated Supavisor owner. Never use this on a replica managed concurrently
// by the HA Agent or by another deployment controller.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	pool "supabase-manager/apps/provisioner/internal/hapooler"
)

var invalid = errors.New("pool identity or state unconfirmed")
var idRE = regexp.MustCompile("^[0-9a-f]{64}$")
var nameRE = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$")

type replica struct {
	Name, Source, Destination    string
	Session, Transaction         netip.AddrPort
	SessionPort, TransactionPort int
}
type config struct {
	TenantID, ExternalID, Network, Image string
	From, To                             pool.Endpoint
	Replicas                             []replica
}

func (c config) routes() ([]pool.TCPRoute, error) {
	if !nameRE.MatchString(c.ExternalID) || !nameRE.MatchString(c.Network) || !strings.HasPrefix(c.Image, "sha256:") || !idRE.MatchString(c.Image[7:]) || len(c.Replicas) < 1 || len(c.Replicas) > 32 || c.From == c.To {
		return nil, invalid
	}
	ids := map[string]bool{}
	ports := map[int]bool{}
	var routes []pool.TCPRoute
	for _, r := range c.Replicas {
		if !nameRE.MatchString(r.Name) || !idRE.MatchString(r.Source) || !idRE.MatchString(r.Destination) || r.Source == r.Destination || ids[r.Source] || ids[r.Destination] || ids[r.Name] || !r.Session.IsValid() || !r.Transaction.IsValid() || r.Session.Port() == 0 || r.Transaction.Port() == 0 {
			return nil, invalid
		}
		ids[r.Source], ids[r.Destination], ids[r.Name] = true, true, true
		for i, port := range []int{r.SessionPort, r.TransactionPort} {
			if port < 1024 || port > 65535 || ports[port] {
				return nil, invalid
			}
			ports[port] = true
			routes = append(routes, pool.TCPRoute{Name: r.Name + strconv.Itoa(i), Replica: r.Name, Listen: []netip.AddrPort{r.Session, r.Transaction}[i], Pool: pool.Endpoint{Host: "127.0.0.1", Port: port}})
		}
	}
	return routes, nil
}

type runner func(context.Context, []string, string, ...string) ([]byte, error)

func execute(ctx context.Context, env []string, prog string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "LANG=C"}, env...)
	return cmd.Output()
}

type owner struct {
	config
	run   runner
	lease func() bool
}

func (o *owner) WithLease(ctx context.Context, fn func() error) error {
	if ctx.Err() != nil || !o.lease() {
		return invalid
	}
	if err := fn(); err != nil {
		return err
	}
	if ctx.Err() != nil || !o.lease() {
		return invalid
	}
	return nil
}

type container struct {
	ID, Image string
	Config    struct{ Env []string }
	State     struct {
		Status                      string
		Running, Paused, Restarting bool
	}
	HostConfig struct {
		NetworkMode                             string
		AutoRemove, Privileged, PublishAllPorts bool
		PortBindings                            map[string][]struct{ HostIP, HostPort string }
		RestartPolicy                           struct{ Name string }
	}
}

func (o *owner) inspect(ctx context.Context, r replica, e pool.Endpoint) (bool, map[string]string, error) {
	id := r.Source
	if e == o.To {
		id = r.Destination
	} else if e != o.From {
		return false, nil, invalid
	}
	raw, err := o.run(ctx, nil, "docker", "container", "inspect", "--format", "{{json .}}", id)
	defer clear(raw)
	var c container
	if err != nil || json.Unmarshal(raw, &c) != nil || c.ID != id || c.Image != o.Image || c.State.Paused || c.State.Restarting || c.State.Running != (c.State.Status == "running") || (!c.State.Running && c.State.Status != "exited" && c.State.Status != "created") {
		return false, nil, invalid
	}
	h := c.HostConfig
	if h.AutoRemove || h.Privileged || h.PublishAllPorts || h.NetworkMode != o.Network || h.RestartPolicy.Name != "no" || len(h.PortBindings) != 2 {
		return false, nil, invalid
	}
	for name, port := range map[string]int{"5432/tcp": r.SessionPort, "6543/tcp": r.TransactionPort} {
		bindings := h.PortBindings[name]
		if len(bindings) != 1 || bindings[0].HostIP != "127.0.0.1" || bindings[0].HostPort != strconv.Itoa(port) {
			return false, nil, invalid
		}
	}
	env := map[string]string{}
	for _, kv := range c.Config.Env {
		k, v, ok := strings.Cut(kv, "=")
		if _, seen := env[k]; !ok || seen {
			return false, nil, invalid
		}
		env[k] = v
	}
	u, err := url.Parse(env["DATABASE_URL"])
	if err != nil || u.Scheme != "ecto" || u.Host != net.JoinHostPort(e.Host, strconv.Itoa(e.Port)) || u.Path != "/_supabase" || u.User == nil || u.User.Username() != "supabase_admin" || u.RawQuery != "" || u.Fragment != "" || env["POSTGRES_HOST"] != e.Host || env["POSTGRES_PORT"] != strconv.Itoa(e.Port) || env["POOLER_TENANT_ID"] != o.ExternalID || env["POSTGRES_DB"] != "postgres" || env["POSTGRES_PASSWORD"] == "" {
		return false, nil, invalid
	}
	if pass, ok := u.User.Password(); !ok || pass != env["POSTGRES_PASSWORD"] {
		return false, nil, invalid
	}
	return c.State.Running, env, nil
}
func sockets(raw []byte) (int, error) {
	n, headers := 0, 0
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 4 {
			return 0, invalid
		}
		if fields[1] == "local_address" {
			headers++
			continue
		}
		_, port, ok := strings.Cut(fields[1], ":")
		if !ok {
			return 0, invalid
		}
		if (port == "1538" || port == "198F") && fields[3] != "0A" && fields[3] != "06" {
			n++
		}
	}
	if headers != 2 {
		return 0, invalid
	}
	return n, nil
}
func (o *owner) probe(ctx context.Context, r replica, e pool.Endpoint, env map[string]string) bool {
	for _, port := range []int{r.SessionPort, r.TransactionPort} {
		raw, err := o.run(ctx, []string{"PGCONNECT_TIMEOUT=3", "PGPASSWORD=" + env["POSTGRES_PASSWORD"]}, "psql", "-XAtqw", "-h", "127.0.0.1", "-p", strconv.Itoa(port), "-U", "postgres."+o.ExternalID, "-d", "postgres", "-c", "SELECT current_database(),current_user,NOT pg_is_in_recovery(),current_setting('transaction_read_only')='off'")
		if err != nil || strings.TrimSpace(string(raw)) != "postgres|postgres|t|t" {
			return false
		}
	}
	return true
}

// Only the pinned containers may own this tenant. Include stopped
// containers and refuse to overlap a maintenance worker left by a crash.
func (o *owner) inventory(ctx context.Context) error {
	wanted := map[string]bool{}
	for _, r := range o.Replicas {
		wanted[r.Source] = true
		wanted[r.Destination] = true
	}
	raw, err := o.run(ctx, nil, "docker", "container", "ls", "--all", "--no-trunc", "--filter", "ancestor="+o.Image, "--format", "{{.ID}}")
	if err != nil {
		return invalid
	}
	for _, id := range strings.Fields(string(raw)) {
		if !wanted[id] {
			return invalid
		}
		delete(wanted, id)
	}
	if len(wanted) != 0 {
		return invalid
	}
	return nil
}

func (o *owner) Observe(ctx context.Context) ([]pool.Observation, error) {
	if !o.lease() || o.inventory(ctx) != nil {
		return nil, invalid
	}
	rows := make([]pool.Observation, 0, len(o.Replicas))
	for _, r := range o.Replicas {
		row := pool.Observation{Name: r.Name, Stopped: true}
		for _, e := range []pool.Endpoint{o.From, o.To} {
			live, env, err := o.inspect(ctx, r, e)
			if err != nil {
				return nil, err
			}
			if !live {
				continue
			}
			if !row.Stopped {
				return nil, invalid
			}
			id := r.Source
			if e == o.To {
				id = r.Destination
			}
			raw, err := o.run(ctx, nil, "docker", "exec", id, "cat", "/proc/net/tcp", "/proc/net/tcp6")
			if err != nil {
				return nil, invalid
			}
			n, err := sockets(raw)
			if err != nil {
				return nil, err
			}
			row.Stopped, row.Target, row.Clients = false, e, n
			row.Ready = n == 0 && o.probe(ctx, r, e, env)
		}
		if row.Stopped {
			for _, port := range []int{r.SessionPort, r.TransactionPort} {
				d := net.Dialer{Timeout: time.Second}
				conn, err := d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
				if err == nil {
					conn.Close()
					return nil, invalid
				}
				if !errors.Is(err, syscall.ECONNREFUSED) {
					return nil, invalid
				}
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}
func (o *owner) Stop(ctx context.Context) error {
	return o.WithLease(ctx, func() error {
		rows, err := o.Observe(ctx)
		if err != nil {
			return invalid
		}
		for _, row := range rows {
			if row.Clients != 0 {
				return pool.ErrDrain
			}
		}
		for i, row := range rows {
			if row.Stopped {
				continue
			}
			id := o.Replicas[i].Source
			if row.Target == o.To {
				id = o.Replicas[i].Destination
			}
			if !o.lease() {
				return invalid
			}
			if _, err := o.run(ctx, nil, "docker", "stop", "--time", "30", id); err != nil {
				return invalid
			}
		}
		return nil
	})
}
func (o *owner) Start(ctx context.Context, e pool.Endpoint) error {
	return o.WithLease(ctx, func() error {
		for _, r := range o.Replicas {
			live, _, err := o.inspect(ctx, r, e)
			if err != nil || live || !o.lease() {
				return invalid
			}
			id := r.Source
			if e == o.To {
				id = r.Destination
			}
			if _, err := o.run(ctx, nil, "docker", "start", id); err != nil {
				return invalid
			}
		}
		for {
			rows, err := o.Observe(ctx)
			if err != nil {
				return err
			}
			ready := true
			for _, row := range rows {
				if !row.Ready || row.Target != e {
					ready = false
				}
			}
			if ready {
				return nil
			}
			select {
			case <-ctx.Done():
				return invalid
			case <-time.After(500 * time.Millisecond):
			}
		}
	})
}
func (o *owner) Eval(ctx context.Context, e pool.Endpoint, script []byte, extra map[string]string) error {
	return o.WithLease(ctx, func() error {
		if o.inventory(ctx) != nil {
			return invalid
		}
		if !bytes.Equal(script, pool.VerifyScript()) && !bytes.Equal(script, pool.MoveScript()) {
			return invalid
		}
		_, env, err := o.inspect(ctx, o.Replicas[0], e)
		if err != nil {
			return err
		}
		args := []string{"run", "--name", "sbi-ha-pool-" + o.TenantID, "--rm", "--pull=never", "--network", o.Network, "--log-driver=none", "--entrypoint", "/app/bin/supavisor"}
		var vars []string
		for _, k := range []string{"DATABASE_URL", "POSTGRES_HOST", "POSTGRES_PORT", "POSTGRES_DB", "POSTGRES_PASSWORD", "POOLER_TENANT_ID", "POOLER_MAX_CLIENT_CONN", "POOLER_DEFAULT_POOL_SIZE", "POOLER_POOL_MODE", "DB_POOL_SIZE", "SECRET_KEY_BASE", "VAULT_ENC_KEY", "API_JWT_SECRET", "METRICS_JWT_SECRET", "PORT", "REGION", "ERL_AFLAGS", "ERL_FLAGS", "CLUSTER_POSTGRES"} {
			if v, ok := env[k]; ok {
				vars = append(vars, k+"="+v)
				args = append(args, "--env", k)
			}
		}
		for k, v := range extra {
			if k == "POSTGRES_HOST" || k == "POSTGRES_PORT" {
				if v != env[k] {
					return invalid
				}
				continue
			}
			if !strings.HasPrefix(k, "HA_") {
				return invalid
			}
			vars = append(vars, k+"="+v)
			args = append(args, "--env", k)
		}
		args = append(args, o.Image, "eval", string(script))
		if _, err := o.run(ctx, vars, "docker", args...); err != nil {
			return fmt.Errorf("isolated worker: %w", invalid)
		}
		return nil
	})
}

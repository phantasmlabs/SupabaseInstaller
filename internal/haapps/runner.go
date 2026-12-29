// Package haapps owns private PostgREST replicas and Edge Runtime replicas.
// Without an explicit release selection, Edge exposes only the health endpoint.
package haapps

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

type Runner struct {
	ReadReplicas bool
	modules      map[FunctionRelease][]string
	LocalLogs    bool
	Root         string
	Functions    []FunctionRelease
}
type command func(context.Context, []string, ...string) ([]byte, error)

var unavailable = errors.New("HA application unavailable")
var digest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
var dockerID = regexp.MustCompile("^[0-9a-f]{64}$")

const (
	owner       = "io.supabase-manager.ha.app"
	restImage   = "postgrest/postgrest:v14.12"
	edgeImage   = "supabase/edge-runtime:v1.74.0"
	probeImage  = "supabase/postgres-meta:v0.100.1"
	caPath      = "/etc/pg-ca.crt"
	edgePrelude = `umask 077
mkdir -p /tmp/main
cat >/tmp/main/index.ts <<'TS'
`
	edgeScript = edgePrelude + `Deno.serve({hostname:"0.0.0.0",port:9000}, req =>
 new Response("ok", {status:req.method==="GET" && new URL(req.url).pathname==="/health"?200:404}))
` + edgeLaunch
	edgeLaunch = `TS
export HOME=/tmp DENO_DIR=/tmp/deno
exec /usr/local/bin/edge-runtime start --main-service /tmp/main`
	probeScript = `fetch(process.argv[1],{redirect:"error",signal:AbortSignal.timeout(2500)}).then(async r=>{await r.arrayBuffer();process.exit(r.status===200?0:1)}).catch(()=>process.exit(1))`
)

func docker(ctx context.Context, env []string, args ...string) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(args) > 1 && args[0] == "container" && slices.Contains([]string{"create", "start", "stop", "rm", "update"}, args[1]) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	return cmd.Output()
}

func (r Runner) Apply(ctx context.Context, q contracts.HAAppRequest) error {
	if err := r.apply(ctx, q, docker); err != nil {
		return unavailable
	}
	return nil
}

type mount struct {
	Type, Source, Target string
	ReadOnly             bool
}
type container struct {
	ID, Name, Image, Path string
	Args                  []string
	Config                struct {
		Labels map[string]string
		User   string
	}
	State      struct{ Running, Paused, Restarting, Dead bool }
	HostConfig struct {
		Mounts                                      []mount
		Privileged, PublishAllPorts, ReadonlyRootfs bool
		CapDrop, SecurityOpt, CapAdd, Binds         []string
		PortBindings                                map[string]any
		RestartPolicy                               struct{ Name string }
		LogConfig                                   struct {
			Type   string
			Config map[string]string
		}
	}
	NetworkSettings struct {
		Networks map[string]struct {
			NetworkID string
			Aliases   []string
		}
	}
}
type member struct {
	env                                                    []string
	configErr                                              error
	localLogs                                              bool
	name, alias, label, entry, image, scope, network, path string
	args                                                   []string
	mounts                                                 []mount
}

// Keep receipt hashes stable across start, check and stop.
func (m *member) bindLabel(suffix string) {
	m.label = fmt.Sprintf("%x", sha256.Sum256([]byte(m.label+"\x00"+suffix)))
}

func (r Runner) postgresMount(q contracts.HAAppRequest) []mount {
	src := filepath.Join(r.Root, ".ha-trust-"+q.DCS.Workspace.NodeID, q.DCS.Trust.ID, "postgres", "pg-ca.crt")
	return []mount{{"bind", src, caPath, true}}
}

// Clients that accept only one host spread over the planned writer proxies.
func writerHost(q contracts.HAAppRequest, i int) string {
	return q.Hosts[(int(q.DCS.Workspace.Seat[0]-'A')+i-1)%len(q.Hosts)]
}

func (r Runner) member(q contracts.HAAppRequest, svc string, i int) member {
	w, t := q.DCS.Workspace, q.DCS.Trust
	alias := fmt.Sprintf("%s-%s-%d", svc, strings.ToLower(w.Seat), i)
	identity := []string{"v1", q.ID, q.PrimaryID, q.StandbyID, q.SeedID, q.SystemID, q.DCS.ID, w.ID, w.SHA256, t.ID, t.SHA256, w.NodeID, w.Seat, w.ServerID, w.ManifestSHA256, alias, strconv.Itoa(q.Rest), strconv.Itoa(q.Functions), strconv.Itoa(q.Pool), strings.Join(q.Hosts, ",")}
	m := member{localLogs: r.LocalLogs, alias: alias, name: w.Scope + "-" + alias, scope: w.Scope, label: fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(identity, "\x00"))))}
	switch svc {
	case "auth":
		r.configureAuth(&m, q)
	case "storage":
		m.configErr = r.configureStorage(&m, q, i)
	case "supavisor":
		m.configErr = r.configureSupavisor(&m, q, i)
	case "rest", "rest-ro":
		m.entry = "postgrest"
		m.path = "http://127.0.0.1:3000/"
		// A healthy process on a primary or lagging replica must be allowed to
		// stay up. Envoy probes the guarded SQL endpoint for readiness.
		if svc == "rest-ro" {
			m.path = "http://127.0.0.1:3001/live"
		}
		m.mounts = r.postgresMount(q)
	default:
		m.entry = "/bin/sh"
		m.args = []string{"-ec", edgeScript}
		m.path = "http://127.0.0.1:9000/health"
		r.configureEdge(&m, w.ServerID, q.RequireJWT)
	}
	return m
}

func currentUser() string { return fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid()) }

// PostgREST can exit cleanly on overload. Docker must also recover a zero
// exit status, while preserving intentional operator stops.
func (m member) restartPolicy() string {
	if m.entry == "postgrest" {
		return "unless-stopped"
	}
	return "no"
}

func (m member) create(q contracts.HAAppRequest) ([]string, []string) {
	a := []string{"container", "create", "--pull=never", "--name", m.name, "--label", owner + "=" + m.label, "--network", m.scope, "--network-alias", m.alias, "--restart=" + m.restartPolicy(), "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", currentUser(), "--entrypoint", m.entry, "--tmpfs", "/tmp:rw,nosuid,nodev,mode=1777,size=64m"}
	if q.Action == "start" {
		a = append(a, "--label", identityLabel+"="+projectIdentity(q))
	}
	if m.localLogs {
		a = append(a, "--log-driver=local", "--log-opt=max-size=1m", "--log-opt=max-file=2")
	} else {
		a = append(a, "--log-driver=none")
	}
	var env []string
	if m.entry == authEntry {
		env, a = authCreate(q, a)
	} else if m.env != nil {
		env = m.env
		for _, v := range env {
			name, _, _ := strings.Cut(v, "=")
			a = append(a, "--env", name)
		}
	} else if m.entry == "postgrest" {
		// Co-located processes otherwise each size their parallel GC to the
		// entire host. Keep the SQL pool independent of runtime scheduling.
		a = append(a, "--env", "GHCRTS=-N2 -A4m -qg")
		hosts := make([]string, len(q.Hosts))
		for i, h := range q.Hosts {
			hosts[i] = h + ":5432"
		}
		attrs := "read-write"
		if strings.HasPrefix(m.alias, "rest-ro-") {
			hosts = []string{"pg-" + strings.ToLower(q.DCS.Workspace.Seat) + ":5432"}
			attrs = "any&options=-c%20default_transaction_read_only%3Don"
			a = append(a, "--env", "PGRST_DB_CHANNEL_ENABLED=false", "--env", "PGRST_DB_CONFIG=false", "--env", "PGRST_DB_TX_END=rollback", "--env", "PGRST_ADMIN_SERVER_PORT=3001", "--env", "PGRST_DB_PRE_REQUEST=sbi_read_guard.require_fresh_replica")
		}
		uri := "postgresql://" + url.UserPassword("authenticator", q.Password).String() + "@" + strings.Join(hosts, ",") + "/postgres?sslmode=verify-full&sslrootcert=" + caPath + "&target_session_attrs=" + attrs + "&connect_timeout=3"
		env = []string{"PGRST_DB_URI=" + uri, "PGRST_JWT_SECRET=" + q.JWTSecret}
		a = append(a, "--env", "PGRST_DB_URI", "--env", "PGRST_JWT_SECRET", "--env", "PGRST_DB_ANON_ROLE=anon", "--env", "PGRST_DB_SCHEMAS=public")
		a = appendPoolArgs(a, q.Pool)
	} else if q.RequireJWT {
		env = []string{"HA_EDGE_JWT_SECRET=" + q.JWTSecret}
		a = append(a, "--env", "HA_EDGE_JWT_SECRET")
	}
	for _, b := range m.mounts {
		a = append(a, "--mount", "type=bind,src="+b.Source+",dst="+b.Target+",readonly")
	}
	return env, append(append(a, m.image), m.args...)
}

// PostgREST opens SQL sessions on demand up to the preflight allocation.
// Give small pools more time to reuse a scarce warm connection. Larger
// pools replace stale sessions sooner on checkout and bound queueing time.
// max-idletime does not guarantee background shrinkage in v14.12.
// Acquisition only limits waiting for a slot, never a running transaction.
func appendPoolArgs(args []string, limit int) []string {
	wait, idle := 4, 30
	switch {
	case limit >= 16:
		wait, idle = 1, 10
	case limit >= 8:
		wait, idle = 2, 15
	}
	return append(args,
		"--env", "PGRST_DB_POOL="+strconv.Itoa(limit),
		"--env", "PGRST_DB_POOL_ACQUISITION_TIMEOUT="+strconv.Itoa(wait),
		"--env", "PGRST_DB_POOL_MAX_IDLETIME="+strconv.Itoa(idle),
		"--env", "PGRST_DB_POOL_MAX_LIFETIME=1800")
}

func containerIDs(ctx context.Context, run command, filter string) (string, error) {
	out, err := run(ctx, nil, "container", "ls", "--all", "--no-trunc", "--filter", filter, "--format", "{{.ID}}")
	return strings.TrimSpace(string(out)), err
}

func (m member) lookup(ctx context.Context, run command) (string, error) {
	id, err := containerIDs(ctx, run, "name=^/"+m.name+"$")
	if err != nil || id != "" && !dockerID.MatchString(id) {
		return "", unavailable
	}
	if v, err := containerIDs(ctx, run, "label="+owner+"="+m.label); err != nil || id != v {
		return "", unavailable
	}
	return id, nil
}
func (m member) inspect(ctx context.Context, run command, id string) (container, bool) {
	var c container
	// Exclude Config.Env, which contains connection credentials.
	raw, err := run(ctx, nil, "container", "inspect", "--format", `{"ID":{{json .Id}},"Name":{{json .Name}},"Image":{{json .Image}},"Path":{{json .Path}},"Args":{{json .Args}},"Config":{"Labels":{{json .Config.Labels}},"User":{{json .Config.User}}},"State":{{json .State}},"HostConfig":{{json .HostConfig}},"NetworkSettings":{"Networks":{{json .NetworkSettings.Networks}}}}`, id)
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return c, false
	}
	return c, c.ID == id && c.Name == "/"+m.name && c.Config.Labels[owner] == m.label && c.Path == m.entry && slices.Equal(c.Args, m.args)
}
func (m member) matches(c container) bool {
	h := c.HostConfig
	n := c.NetworkSettings.Networks[m.scope]
	logsOK := h.LogConfig.Type == "none" || m.localLogs && h.LogConfig.Type == "local" && h.LogConfig.Config["max-size"] == "1m" && h.LogConfig.Config["max-file"] == "2"
	if c.Image != m.image || len(h.Binds) > 0 || c.State.Paused || c.State.Restarting || c.State.Dead ||
		c.Config.User != currentUser() || len(h.CapAdd) > 0 || !slices.Contains(h.CapDrop, "ALL") || !slices.Contains(h.SecurityOpt, "no-new-privileges") ||
		!logsOK || h.Privileged || h.PublishAllPorts || !h.ReadonlyRootfs || len(h.PortBindings) != 0 || (h.RestartPolicy.Name != "no" && h.RestartPolicy.Name != m.restartPolicy()) ||
		len(h.Mounts) != len(m.mounts) || len(c.NetworkSettings.Networks) != 1 || !slices.Contains(n.Aliases, m.alias) ||
		(c.State.Running || n.NetworkID != "") && n.NetworkID != m.network {
		return false
	}
	for _, b := range m.mounts {
		// Docker Desktop may expose the translated VM bind path.
		if runtime.GOOS == "darwin" && b.Type == "bind" && !slices.Contains(h.Mounts, b) {
			b.Source = "/host_mnt" + b.Source
		}
		if !slices.Contains(h.Mounts, b) {
			return false
		}
	}
	return true
}

func (m member) ensure(ctx context.Context, q contracts.HAAppRequest, run command, identity *replicaIdentity) (string, error) {
	id, err := m.lookup(ctx, run)
	if err != nil {
		return "", err
	}
	if id == "" {
		switch q.Action {
		case "probe", "stop":
			return "", nil
		case "start":
			env, args := m.create(q)
			out, err := run(ctx, env, args...)
			id = strings.TrimSpace(string(out))
			if err != nil || !dockerID.MatchString(id) {
				return "", unavailable
			}
		default:
			return "", unavailable
		}
	}
	c, ok := m.inspect(ctx, run, id)
	// A previous Supavisor worker must be stoppable before the updated
	// tenant bootstrap can run. Never use a legacy script for startup.
	if !ok && q.Action == "stop" && m.entry == "/app/bin/supavisor" && len(c.Args) == 2 && c.Args[0] == "eval" &&
		fmt.Sprintf("%x", sha256.Sum256([]byte(c.Args[1]))) == "713fcb356c68ec1e27498cacbd5c6f471c2f8a24d062431cdd95a312c5faa436" {
		m.args = c.Args
		c, ok = m.inspect(ctx, run, id)
	}
	if !ok {
		return "", unavailable
	}
	if q.Action == "stop" {
		if c.State.Running || c.State.Restarting {
			if _, err = run(ctx, nil, "container", "stop", "--time", "10", id); err != nil {
				return "", err
			}
		}
		_, err = run(ctx, nil, "container", "rm", id)
		return "", err
	}
	if !m.matches(c) || !identity.accept(c.Config.Labels) {
		return "", unavailable
	}
	if q.Action == "probe" {
		return "", nil
	}
	// Upgrade existing containers only on an authenticated start, after
	// validating the image, mounts, ownership and project identity.
	if q.Action == "start" && c.HostConfig.RestartPolicy.Name != m.restartPolicy() {
		if _, err = run(ctx, nil, "container", "update", "--restart="+m.restartPolicy(), id); err != nil {
			return "", err
		}
		c, ok = m.inspect(ctx, run, id)
		if !ok || !m.matches(c) || !identity.accept(c.Config.Labels) || c.HostConfig.RestartPolicy.Name != m.restartPolicy() {
			return "", unavailable
		}
	}
	if !c.State.Running && q.Action == "start" {
		if _, err = run(ctx, nil, "container", "start", id); err != nil {
			return "", err
		}
		c, ok = m.inspect(ctx, run, id)
		if !ok || !m.matches(c) || !identity.accept(c.Config.Labels) {
			return "", unavailable
		}
	}
	if !c.State.Running {
		return "", unavailable
	}
	return id, nil
}

func (r Runner) apply(ctx context.Context, q contracts.HAAppRequest, run command) error {
	return r.visit(ctx, q, run, nil)
}
func (r Runner) visit(ctx context.Context, q contracts.HAAppRequest, run command, collect func(string, string) error) error {
	if ctx.Err() != nil || !q.ValidAt(time.Now()) || !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") {
		return unavailable
	}
	if q.Action == "start" && (len(q.Releases) > 0 || len(r.Functions) > 0) {
		artifacts, err := r.lockArtifacts(ctx, q)
		if err != nil {
			return unavailable
		}
		defer artifacts.Close()
	}
	r, err := r.provisionFunctions(q)
	if err != nil {
		return unavailable
	}
	readers := 0
	if r.ReadReplicas || q.Action == "stop" {
		readers = 1
	}
	groups := []struct {
		name, image string
		n           int
	}{{"rest", restImage, q.Rest}, {"rest-ro", restImage, readers}, {"functions", edgeImage, q.Functions}, {"auth", authImage, q.Auth}, {"storage", storageImage, q.Storage}, {"supavisor", supavisorImage, q.Supavisor}}
	images := map[string]string{}
	var net struct {
		ID, Name, Driver     string
		Internal, Attachable bool
	}
	if q.Action != "stop" {
		scope := q.DCS.Workspace.Scope
		out, err := run(ctx, nil, "network", "inspect", "--format", "{{json .}}", scope)
		if err != nil || json.Unmarshal(out, &net) != nil || net.Name != scope || net.ID == "" || !net.Internal || !(net.Driver == "bridge" || net.Driver == "overlay" && net.Attachable) {
			return unavailable
		}
		tags := []string{probeImage}
		for _, group := range groups {
			if group.n > 0 && !slices.Contains(tags, group.image) {
				tags = append(tags, group.image)
			}
		}
		for _, tag := range tags {
			var img struct {
				ID     string
				Config struct{ Volumes map[string]any }
			}
			raw, err := run(ctx, nil, "image", "inspect", "--format", "{{json .}}", tag)
			if err != nil || json.Unmarshal(raw, &img) != nil || !digest.MatchString(img.ID) || len(img.Config.Volumes) != 0 {
				return unavailable
			}
			images[tag] = img.ID
		}
	}
	identity := newReplicaIdentity(q)
	for _, group := range groups {
		for i := 1; i <= group.n; i++ {
			m := r.member(q, group.name, i)
			if m.configErr != nil {
				return unavailable
			}
			m.image, m.network = images[group.image], net.ID
			id, err := m.ensure(ctx, q, run, &identity)
			if err != nil {
				return err
			}
			if id == "" {
				continue
			}
			if collect == nil {
				err = m.health(ctx, id, images[probeImage], run)
			} else if group.name == "rest" || group.name == "functions" {
				err = collect(group.name, id)
			}
			if err != nil {
				return err
			}
		}
	}
	if q.Action == "stop" {
		// Always stop the containers first, even if the cache is damaged.
		artifacts, err := r.lockArtifacts(ctx, q)
		if err != nil || artifacts == nil {
			return err
		}
		defer artifacts.Close()
		return reclaimArtifacts(ctx, artifacts, q.DCS.Workspace, run)
	}
	return ctx.Err()
}

func (m member) health(ctx context.Context, id, client string, run command) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	script := probeScript
	if m.entry == "/app/bin/supavisor" {
		script = strings.Replace(probeScript, "r.status===200", "r.status===204", 1)
	}
	for {
		_, err := run(ctx, nil, "run", "--pull=never", "--rm", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", "65534:65534", "--network", "container:"+id, "--entrypoint", "node", client, "-e", script, m.path)
		if err == nil && m.entry == "/app/bin/supavisor" {
			// Phoenix opens before tenant initialization commits.
			_, err = run(ctx, nil, "exec", id, "/bin/sh", "-ec", "test -s /tmp/tenant-ready")
		}
		if err == nil {
			c, ok := m.inspect(ctx, run, id)
			if ok && c.State.Running && m.matches(c) {
				return ctx.Err()
			}
			return unavailable
		}
		select {
		case <-ctx.Done():
			return unavailable
		case <-time.After(500 * time.Millisecond):
		}
	}
}

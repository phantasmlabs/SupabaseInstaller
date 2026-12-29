package hawriter

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

type Runner struct {
	Root, Image string
	// Gates must come from trusted local enrollment, never Manager requests.
	// All zero retains the existing Patroni-probed internal SQL route.
	Gates [3]netip.AddrPort
}

type command func(context.Context, ...string) ([]byte, error)

var (
	digest   = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
	dockerID = regexp.MustCompile("^[0-9a-f]{64}$")
)

const (
	entry = "/usr/local/bin/envoy"
	owner = "io.supabase-manager.ha.writer"
)

func docker(ctx context.Context, args ...string) ([]byte, error) {
	// Hold the node locks while an issued mutation settles even when the
	// Manager loses its connection. Never begin a second mutation after
	// cancellation. Bound the wait independently of a wedged daemon.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(args) > 1 && args[0] == "container" && slices.Contains([]string{"create", "start", "stop", "rm", "run"}, args[1]) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	return cmd.Output()
}

// Apply never returns engine output, CLI arguments or host paths.
func (r Runner) Apply(ctx context.Context, req contracts.HAWriterRequest) error {
	if r.apply(ctx, req, docker) != nil {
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
		CapDrop, SecurityOpt, CapAdd                []string
		PortBindings                                map[string]any
		RestartPolicy                               struct{ Name string }
		LogConfig                                   struct{ Type string }
	}
	NetworkSettings struct {
		Networks map[string]struct {
			NetworkID string
			Aliases   []string
		}
	}
}

type member struct {
	name, alias, label, image, scope, network string
	args                                      []string
	mounts                                    []mount
}

func (r Runner) member(req contracts.HAWriterRequest) (member, error) {
	root := r.Root
	w, t := req.DCS.Workspace, req.DCS.Trust
	if !req.ValidAt(time.Now()) || !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root || strings.ContainsAny(root, ",\"\n\r") {
		return member{}, unavailable
	}
	files, err := w.Files()
	if err != nil {
		return member{}, unavailable
	}
	alias := "writer-" + strings.ToLower(w.Seat)
	m := member{scope: w.Scope, name: w.Scope + "-" + alias, alias: alias, image: r.Image}
	// The operation binds immutable delivery identities, never request actions.
	identity := []string{"v1", req.ID, req.PrimaryID, req.StandbyID, req.SeedID, req.SystemID, req.DCS.ID,
		w.ID, w.SHA256, t.ID, t.SHA256, w.NodeID, w.Seat, w.ServerID, w.ManifestSHA256}
	if r.Gates != ([3]netip.AddrPort{}) {
		identity = append(identity, "gated-v1")
		for i, g := range r.Gates {
			ip := g.Addr()
			if !ip.Is4() || !ip.IsPrivate() || g.Port() < 1024 || g.Port() == 5432 || int(g.Port()) != w.Placements[i].WriterPort {
				return member{}, unavailable
			}
			for _, prior := range r.Gates[:i] {
				if prior.Addr() == ip {
					return member{}, unavailable
				}
			}
			identity = append(identity, g.String())
		}
	}
	m.label = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(identity, "\x00"))))
	rendered, err := routeConfig(files["writer.json"], r.Gates)
	if err != nil {
		return member{}, unavailable
	}
	m.args = []string{"--disable-hot-restart", "--concurrency", "1", "-l", "warning", "--config-yaml", rendered}
	if r.Gates == ([3]netip.AddrPort{}) {
		m.mounts = []mount{{"bind", filepath.Join(root, ".ha-trust-"+w.NodeID, t.ID, "postgres", "pg-ca.crt"), caPath, true}}
	}
	return m, nil
}

// PrepareGated performs only the locked container operation. The caller
// must run Apply(check) without holding the lock used to renew permits,
// then revalidate ownership before acknowledging the operation.
func (r Runner) PrepareGated(ctx context.Context, req contracts.HAWriterRequest) error {
	if r.Gates == ([3]netip.AddrPort{}) || (req.Action != "start" && req.Action != "check") {
		return unavailable
	}
	return r.ensure(ctx, req, docker, false)
}

func (r Runner) apply(ctx context.Context, req contracts.HAWriterRequest, run command) error {
	return r.ensure(ctx, req, run, true)
}

func (r Runner) ensure(ctx context.Context, req contracts.HAWriterRequest, run command, wait bool) error {
	m, err := r.member(req)
	if err != nil || ctx.Err() != nil {
		return unavailable
	}
	switch req.Action {
	case "probe", "start", "check":
		if !digest.MatchString(r.Image) || !m.environment(ctx, run) {
			return unavailable
		}
	case "stop":
	default:
		return unavailable
	}
	// Only a successful, empty listing means absent. Inspection failure
	// (including a daemon outage) must never acknowledge a removal.
	out, err := run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "name=^/"+m.name+"$", "--format", "{{.ID}}")
	if err != nil {
		return unavailable
	}
	id := strings.TrimSpace(string(out))
	// Docker names can be changed independently of the immutable owner label.
	// Never acknowledge a renamed member as removed or launch a second copy.
	byLabel, err := run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "label="+owner+"="+m.label, "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(string(byLabel)) != id {
		return unavailable
	}
	if id == "" {
		switch req.Action {
		case "stop", "probe":
			return nil
		case "start":
			out, err = run(ctx, m.create()...)
			if err != nil {
				return unavailable
			}
			id = strings.TrimSpace(string(out))
		default:
			return unavailable
		}
	}
	if !dockerID.MatchString(id) {
		return unavailable
	}
	c, ok := m.inspect(ctx, run, id)
	if !ok {
		return unavailable
	}
	if req.Action == "stop" {
		// A disabled or replaced image must not prevent cleanup of a prior run.
		// Require ownership and command identity before touching the container.
		if c.Path != entry || !slices.Equal(c.Args, m.args) {
			return unavailable
		}
		if c.State.Running {
			if _, err := run(ctx, "container", "stop", "--time", "10", id); err != nil {
				return unavailable
			}
		}
		_, err := run(ctx, "container", "rm", id)
		return err
	}
	if !m.matches(c) {
		return unavailable
	}
	if req.Action == "probe" {
		return nil
	}
	if !c.State.Running && req.Action == "start" {
		if _, err := run(ctx, "container", "start", id); err != nil {
			return unavailable
		}
		c, ok = m.inspect(ctx, run, id)
		if !ok || !m.matches(c) {
			return unavailable
		}
	}
	if !c.State.Running {
		return unavailable
	}
	if !wait {
		return nil
	}
	// DNS resolution and health checks converge asynchronously. Never
	// accept a running proxy that has not confirmed the requested leader.
	verify, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The admin snapshot can precede delivery of membership updates to
	// workers. The original DNS configuration has a one-second merge
	// window. Preserve its exact launch arguments for installed containers.
	window := 250 * time.Millisecond
	if r.Gates == ([3]netip.AddrPort{}) {
		window += time.Second
	}
	var since time.Time
	for {
		raw, err := run(verify, "container", "exec", id, "/usr/bin/bash", "-c", stats)
		ready := err == nil && healthy(raw, req.Leader) && verify.Err() == nil
		if !ready {
			since = time.Time{}
		} else if since.IsZero() {
			since = time.Now()
		} else if time.Since(since) >= window {
			return nil
		}
		select {
		case <-verify.Done():
			return unavailable
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func currentUser() string { return fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid()) }

func (m *member) environment(ctx context.Context, run command) bool {
	var image struct {
		ID     string
		Config struct{ Volumes map[string]any }
	}
	var net struct {
		ID, Name, Driver     string
		Internal, Attachable bool
	}
	raw, err := run(ctx, "image", "inspect", "--format", "{{json .}}", m.image)
	if err != nil || json.Unmarshal(raw, &image) != nil || image.ID != m.image || len(image.Config.Volumes) != 0 {
		return false
	}
	raw, err = run(ctx, "network", "inspect", "--format", "{{json .}}", m.scope)
	if err != nil || json.Unmarshal(raw, &net) != nil || net.Name != m.scope || net.ID == "" || !net.Internal || !(net.Driver == "bridge" || net.Driver == "overlay" && net.Attachable) {
		return false
	}
	m.network = net.ID
	return true
}

func (m member) create() []string {
	a := []string{"container", "create", "--pull=never", "--name", m.name, "--label", owner + "=" + m.label, "--network", m.scope, "--network-alias", m.alias, "--restart=no", "--log-driver=none"}
	a = append(a, "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", currentUser(), "--entrypoint", entry)
	for _, b := range m.mounts {
		v := "type=bind,src=" + b.Source + ",dst=" + b.Target
		if b.ReadOnly {
			v += ",readonly"
		}
		a = append(a, "--mount", v)
	}
	return append(append(a, m.image), m.args...)
}

func (m member) inspect(ctx context.Context, run command, id string) (container, bool) {
	var c container
	out, err := run(ctx, "container", "inspect", "--format", "{{json .}}", id)
	if err != nil || json.Unmarshal(out, &c) != nil {
		return c, false
	}
	return c, c.ID == id && c.Name == "/"+m.name && c.Config.Labels[owner] == m.label
}

func (m member) matches(c container) bool {
	h := c.HostConfig
	n := c.NetworkSettings.Networks[m.scope]
	if c.Image != m.image || c.Path != entry || !slices.Equal(c.Args, m.args) || c.State.Paused || c.State.Restarting || c.State.Dead ||
		c.Config.User != currentUser() || len(h.CapAdd) > 0 || !slices.Contains(h.CapDrop, "ALL") || !slices.Contains(h.SecurityOpt, "no-new-privileges") ||
		h.LogConfig.Type != "none" || h.Privileged || h.PublishAllPorts || !h.ReadonlyRootfs || len(h.PortBindings) != 0 || h.RestartPolicy.Name != "no" ||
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

// Package hadcs controls only the local etcd member. The caller validates
// the delivery and holds the workspace and trust locks throughout Apply.
package hadcs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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

type Runner struct{ Image string }

type command func(context.Context, ...string) ([]byte, error)

var (
	errUnavailable = errors.New("HA etcd member unavailable")
	digest         = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
	dockerID       = regexp.MustCompile("^[0-9a-f]{64}$")
)

const (
	entry = "/usr/local/bin/etcd"
	owner = "io.supabase-manager.ha.dcs"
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
func (r Runner) Apply(ctx context.Context, root string, req contracts.HADCSRequest) error {
	if r.apply(ctx, root, req, docker) != nil {
		return errUnavailable
	}
	return nil
}

// CheckMember is only for takeover paths that independently prove an etcd
// quorum via linearizable reads. It verifies the running local member and
// its immutable bindings. Apply("check") continues to require all three
// members, which is appropriate for installation and planned operations.
func (r Runner) CheckMember(ctx context.Context, root string, req contracts.HADCSRequest) error {
	return r.applyMember(ctx, root, req, docker, true)
}

type mount struct {
	Type, Source, Target string
	ReadOnly             bool
}
type container struct {
	ID, Name, Image, Path string
	Args                  []string
	Config                struct{ Labels map[string]string }
	State                 struct{ Running, Paused, Restarting, Dead bool }
	HostConfig            struct {
		Mounts                                      []mount
		Privileged, PublishAllPorts, ReadonlyRootfs bool
		PortBindings                                map[string]any
		RestartPolicy                               struct{ Name string }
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

func (r Runner) apply(ctx context.Context, root string, req contracts.HADCSRequest, run command) error {
	return r.applyMember(ctx, root, req, run, false)
}

func (r Runner) applyMember(ctx context.Context, root string, req contracts.HADCSRequest, run command, localOnly bool) error {
	if localOnly && req.Action != "check" {
		return errUnavailable
	}
	w, t := req.Workspace, req.Trust
	if ctx.Err() != nil || !req.ValidAt(time.Now()) || !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root || strings.ContainsAny(root, ",\"\n\r") {
		return errUnavailable
	}
	files, err := w.Files()
	if err != nil {
		return errUnavailable
	}
	alias := "dcs-" + strings.ToLower(w.Seat)
	m := member{scope: w.Scope, name: w.Scope + "-" + alias, alias: alias, image: r.Image}
	// The operation binds immutable delivery identities, never request actions.
	m.label = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{"v1", req.ID, w.ID, w.SHA256, t.ID, t.SHA256, w.NodeID, w.Seat, w.ServerID, w.ManifestSHA256}, "\x00"))))
	if json.Unmarshal(files["etcd.json"], &m.args) != nil {
		return errUnavailable
	}
	m.mounts = []mount{{"bind", filepath.Join(root, ".ha-work-"+w.NodeID, w.ID, "etcd"), "/dcs", false}}
	for _, leaf := range []string{"server.crt", "server.key", "client-ca.crt", "gateway.crt", "gateway.key", "peer.crt", "peer.key", "peer-ca.crt"} {
		m.mounts = append(m.mounts, mount{"bind", filepath.Join(root, ".ha-trust-"+w.NodeID, t.ID, leaf), "/run/supabase-ha/tls/" + leaf, true})
	}
	switch req.Action {
	case "probe", "start", "check":
		if !digest.MatchString(r.Image) || !m.environment(ctx, run) {
			return errUnavailable
		}
	case "stop":
	default:
		return errUnavailable
	}
	// Only a successful, empty listing means absent. Inspection failure
	// (including a daemon outage) must never acknowledge a removal.
	out, err := run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "name=^/"+m.name+"$", "--format", "{{.ID}}")
	if err != nil {
		return errUnavailable
	}
	id := strings.TrimSpace(string(out))
	// Docker names can be changed independently of the immutable owner label.
	// Never acknowledge a renamed member as removed or launch a second copy.
	byLabel, err := run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "label="+owner+"="+m.label, "--format", "{{.ID}}")
	if err != nil || strings.TrimSpace(string(byLabel)) != id {
		return errUnavailable
	}
	if id == "" {
		switch req.Action {
		case "stop", "probe":
			return nil
		case "start":
			out, err = run(ctx, m.create()...)
			if err != nil {
				return errUnavailable
			}
			id = strings.TrimSpace(string(out))
		default:
			return errUnavailable
		}
	}
	if !dockerID.MatchString(id) {
		return errUnavailable
	}
	c, ok := m.inspect(ctx, run, id)
	if !ok {
		return errUnavailable
	}
	if req.Action == "stop" {
		if c.State.Running {
			if _, err := run(ctx, "container", "stop", "--time", "10", id); err != nil {
				return errUnavailable
			}
		}
		_, err := run(ctx, "container", "rm", id)
		return err
	}
	if !m.matches(c) {
		return errUnavailable
	}
	if req.Action == "probe" {
		return nil
	}
	if !c.State.Running && req.Action == "start" {
		if _, err := run(ctx, "container", "start", id); err != nil {
			return errUnavailable
		}
		c, ok = m.inspect(ctx, run, id)
		if !ok || !m.matches(c) {
			return errUnavailable
		}
	}
	if !c.State.Running {
		return errUnavailable
	}
	if req.Action == "check" && !localOnly {
		args := []string{"container", "run", "--rm", "--pull=never", "--network", m.scope, "--env", "HA_SCOPE=" + m.scope}
		args = append(args, sandbox("/usr/local/bin/ha-dcs-check")...)
		for _, leaf := range []string{"client.crt", "client.key", "server-ca.crt"} {
			args = append(args, "--mount", "type=bind,src="+filepath.Join(root, ".ha-trust-"+w.NodeID, t.ID, leaf)+",dst=/run/supabase-ha/tls/"+leaf+",readonly")
		}
		_, err := run(ctx, append(args, m.image)...)
		return err
	}
	return nil
}

func sandbox(binary string) []string {
	return []string{"--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid()), "--entrypoint", binary}
}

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
	a := []string{"container", "create", "--pull=never", "--name", m.name, "--label", owner + "=" + m.label, "--network", m.scope, "--network-alias", m.alias, "--restart=no"}
	a = append(a, sandbox(entry)...)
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
		h.Privileged || h.PublishAllPorts || !h.ReadonlyRootfs || len(h.PortBindings) != 0 || h.RestartPolicy.Name != "no" ||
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

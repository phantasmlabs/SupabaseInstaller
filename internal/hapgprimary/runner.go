// Package hapgprimary adopts the verified primary and manages non-promotable
// physical replicas under the Agent's workspace and DCS locks.
package hapgprimary

import (
	"bytes"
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
	"supabase-manager/internal/hapgseed"
)

type Runner struct {
	Replacement            *TargetReceipt `json:"-"`
	Image, SeedImage, Root string
	WriterAccess           bool
}

const owner = "io.supabase-manager.ha.primary"
const tmpfs = "rw,noexec,nosuid,nodev,mode=0700,size=2m"
const loadScript = `umask 077; test ! -e /run/supabase-ha/patroni.json; cat >/run/supabase-ha/pending; mv /run/supabase-ha/pending /run/supabase-ha/patroni.json`

var unavailable = errors.New("HA primary unavailable")
var digest = regexp.MustCompile("^sha256:[a-f0-9]{64}$")
var dockerID = regexp.MustCompile("^[a-f0-9]{64}$")

type command func(context.Context, []byte, ...string) ([]byte, error)

func docker(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if args[0] == "container" && slices.Contains([]string{"create", "start", "stop", "rm"}, args[1]) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	return cmd.Output()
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
		Privileged, PublishAllPorts bool
		PortBindings                map[string]any
		RestartPolicy               struct{ Name string }
		Mounts                      []mount
		Tmpfs                       map[string]string
		LogConfig                   struct{ Type string }
	}
	NetworkSettings struct {
		Networks map[string]struct {
			NetworkID string
			Aliases   []string
		}
	}
}
type member struct {
	name, scope, label, image, network string
	alias, owner                       string
	mounts                             []mount
	args                               []string
}

func (r Runner) member(q contracts.HAPrimaryRequest) member {
	w, t := q.DCS.Workspace, q.DCS.Trust
	alias := "pg-" + strings.ToLower(w.Seat)
	m := member{alias: alias, owner: owner, name: w.Scope + "-" + alias, scope: w.Scope, image: r.Image, args: []string{"-euc", startScript, "adopt", q.SystemID}}
	m.label = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{"primary-v1", q.ID, q.SeedID, q.SystemID, q.DCS.ID, w.ID, w.SHA256, t.ID, t.SHA256, w.NodeID, w.ManifestSHA256}, "\x00"))))
	m.mounts = []mount{{"volume", w.Scope + "-data-a", "/var/lib/postgresql/data", false}, {"volume", w.Scope + "-config-a", "/etc/postgresql-custom", false}}
	base := filepath.Join(r.Root, ".ha-trust-"+w.NodeID, t.ID)
	for _, name := range []string{"server-ca.crt", "client.key", "client.crt", "pg-server.key", "pg-server.crt", "pg-ca.crt"} {
		src := base
		if strings.HasPrefix(name, "pg-") {
			src = filepath.Join(base, "postgres")
		}
		m.mounts = append(m.mounts, mount{"bind", filepath.Join(src, name), "/source/" + name, true})
	}
	return m
}
func (m member) create() []string {
	a := []string{"container", "create", "--name", m.name, "--network", m.scope, "--network-alias", m.alias, "--pull=never", "--restart=no", "--no-healthcheck", "--stop-signal=SIGTERM", "--log-driver=none", "--security-opt=no-new-privileges", "--label", m.owner + "=" + m.label, "--tmpfs", runtimeDir + ":" + tmpfs, "--entrypoint", "/bin/bash"}
	for _, mount := range m.mounts {
		spec := "type=" + mount.Type + ",src=" + mount.Source + ",dst=" + mount.Target
		if mount.ReadOnly {
			spec += ",readonly"
		} else {
			spec += ",volume-nocopy"
		}
		a = append(a, "--mount", spec)
	}
	return append(append(a, m.image), m.args...)
}
func (m member) matches(c container) bool {
	h := c.HostConfig
	n := c.NetworkSettings.Networks[m.scope]
	if c.Image != m.image || c.Path != "/bin/bash" || !slices.Equal(c.Args, m.args) || c.State.Paused || c.State.Restarting || c.State.Dead ||
		h.Privileged || h.PublishAllPorts || len(h.PortBindings) != 0 || h.RestartPolicy.Name != "no" || len(h.Mounts) != len(m.mounts) || h.LogConfig.Type != "none" ||
		len(h.Tmpfs) != 1 || h.Tmpfs[runtimeDir] != tmpfs || len(c.NetworkSettings.Networks) != 1 || !slices.Contains(n.Aliases, m.alias) ||
		((c.State.Running || n.NetworkID != "") && n.NetworkID != m.network) {
		return false
	}
	for _, b := range m.mounts {
		// Docker Desktop translates macOS bind sources into its VM namespace.
		if runtime.GOOS == "darwin" && b.Type == "bind" && !slices.Contains(h.Mounts, b) {
			b.Source = "/host_mnt" + b.Source
		}
		if !slices.Contains(h.Mounts, b) {
			return false
		}
	}
	return true
}
func (m *member) environment(ctx context.Context, run command) bool {
	var image struct {
		ID     string
		Config struct{ Volumes map[string]any }
	}
	raw, err := run(ctx, nil, "image", "inspect", "--format", "{{json .}}", m.image)
	if err != nil || json.Unmarshal(raw, &image) != nil || image.ID != m.image || len(image.Config.Volumes) != 0 {
		return false
	}
	var network struct {
		ID, Name, Driver     string
		Internal, Attachable bool
	}
	raw, err = run(ctx, nil, "network", "inspect", "--format", "{{json .}}", m.scope)
	if err != nil || json.Unmarshal(raw, &network) != nil || network.Name != m.scope || network.ID == "" || !network.Internal || !(network.Driver == "bridge" || network.Driver == "overlay" && network.Attachable) {
		return false
	}
	m.network = network.ID
	return true
}
func (m member) inspect(ctx context.Context, run command, id string) (container, bool) {
	var c container
	out, err := run(ctx, nil, "container", "inspect", "--format", "{{json .}}", id)
	ok := err == nil && json.Unmarshal(out, &c) == nil && c.ID == id && c.Name == "/"+m.name && c.Config.Labels[m.owner] == m.label
	return c, ok
}
func (r Runner) Apply(ctx context.Context, q contracts.HAPrimaryRequest) error {
	if r.apply(ctx, q, docker, r.offline) != nil {
		return unavailable
	}
	return nil
}
func (r Runner) offline(ctx context.Context, q contracts.HAPrimaryRequest) error {
	// The preceding locked trust check authenticates both generations.
	// A legacy etcd-only set cannot authorize a password delivery.
	if q.Action != "stop" {
		pg := filepath.Join(r.Root, ".ha-trust-"+q.DCS.Workspace.NodeID, q.DCS.Trust.ID, "postgres")
		if st, err := os.Lstat(pg); err != nil || !st.IsDir() {
			return unavailable
		}
	}
	seed := hapgseed.Runner{Root: r.Root, Image: r.SeedImage}
	if q.Action == "stop" {
		return seed.ConfirmShutdown(ctx, q)
	}
	id, err := seed.Apply(ctx, contracts.HASeedRequest{ID: q.SeedID, DCS: q.DCS, Action: "check"})
	if err != nil || id != q.SystemID {
		return unavailable
	}
	return nil
}
func (r Runner) apply(ctx context.Context, q contracts.HAPrimaryRequest, run command, offline func(context.Context, contracts.HAPrimaryRequest) error) error {
	if ctx.Err() != nil || !q.ValidAt(time.Now()) || !digest.MatchString(r.SeedImage) || !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") {
		return unavailable
	}
	m := r.member(q)
	return m.run(ctx, q, run, offline, func() ([]byte, error) { return r.config(q) }, r.load(loadScript), checkScript, 50*time.Second)
}

func (m member) run(ctx context.Context, q contracts.HAPrimaryRequest, run command, offline func(context.Context, contracts.HAPrimaryRequest) error, payload func() ([]byte, error), load, check string, timeout time.Duration) error {
	if q.Action != "stop" && (!digest.MatchString(m.image) || !m.environment(ctx, run)) {
		return unavailable
	}
	list := func(filter string) (string, error) {
		raw, err := run(ctx, nil, "container", "ls", "--all", "--no-trunc", "--filter", filter, "--format", "{{.ID}}")
		return strings.TrimSpace(string(raw)), err
	}
	id, err := list("name=^/" + m.name + "$")
	if err != nil {
		return unavailable
	}
	byLabel, err := list("label=" + m.owner + "=" + m.label)
	if err != nil || id != byLabel {
		return unavailable
	}
	if id == "" {
		if q.Action == "check" {
			return unavailable
		}
		if err := offline(ctx, q); err != nil {
			return unavailable
		}
		if q.Action != "start" {
			return nil
		}
		out, err := run(ctx, nil, m.create()...)
		if err != nil {
			return unavailable
		}
		id = strings.TrimSpace(string(out))
	}
	if !dockerID.MatchString(id) {
		return unavailable
	}
	c, ok := m.inspect(ctx, run, id)
	if !ok {
		return unavailable
	}
	if q.Action == "stop" {
		if c.State.Running {
			// Bound the CLI wait, but never ask Docker to SIGKILL PostgreSQL.
			if _, err := run(ctx, nil, "container", "stop", "--time", "-1", id); err != nil {
				return unavailable
			}
		}
		if _, err := run(ctx, nil, "container", "rm", id); err != nil {
			return unavailable
		}
		return offline(ctx, q)
	}
	if !m.matches(c) {
		return unavailable
	}
	if q.Action == "probe" {
		return nil
	}
	if !c.State.Running {
		if q.Action != "start" || byLabel != "" {
			return unavailable
		}
		if _, err := run(ctx, nil, "container", "start", id); err != nil {
			return unavailable
		}
		c, ok = m.inspect(ctx, run, id)
		if !ok || !c.State.Running || !m.matches(c) {
			return unavailable
		}
		input, err := payload()
		if err != nil {
			return unavailable
		}
		defer clear(input)
		if _, err := run(ctx, input, "container", "exec", "-i", id, "/bin/bash", "-euc", load); err != nil {
			return unavailable
		}
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	checkArgs := []string{"container", "exec", id, "python3", "-c", check, q.SystemID, m.alias}
	if m.owner == standbyOwner {
		checkArgs = append(checkArgs, m.args[len(m.args)-1])
	}
	for {
		if _, err := run(wait, nil, checkArgs...); err == nil {
			return nil
		}
		if q.Action != "start" {
			return unavailable
		}
		select {
		case <-wait.Done():
			return unavailable
		case <-time.After(time.Second):
		}
		c, ok = m.inspect(wait, run, id)
		if !ok || !c.State.Running || !m.matches(c) {
			return unavailable
		}
	}
}

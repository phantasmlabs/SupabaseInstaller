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
)

type Runner struct {
	Replacement            *TargetReceipt `json:"-"`
	Image, SeedImage, Root string
	WriterAccess           bool
}

const owner = "io.supabase-manager.ha.primary"
const tmpfs = "rw,noexec,nosuid,nodev,mode=0700,size=2m"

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

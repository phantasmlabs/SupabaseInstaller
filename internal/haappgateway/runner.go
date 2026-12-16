package haappgateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

const (
	owner    = "io.supabase-manager.ha.gateway"
	alias    = "managed-gateway"
	imageTag = "envoyproxy/envoy:v1.39.6"
	entry    = "/usr/local/bin/envoy"
	user     = "65534:65534"
)

var unavailable = errors.New("private application gateway unavailable")
var dockerID = regexp.MustCompile("^[a-f0-9]{64}$")

type Runner struct{ ReadReplicas bool }
type command func(context.Context, ...string) ([]byte, error)

func docker(ctx context.Context, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Hold the node lock until a mutation already in progress settles.
	if len(args) > 1 && args[0] == "container" && slices.Contains([]string{"create", "start", "stop", "rm"}, args[1]) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	return cmd.Output()
}

func (r Runner) Apply(ctx context.Context, q contracts.HAGatewayRequest) error {
	if err := r.apply(ctx, q, docker); err != nil {
		return unavailable
	}
	return nil
}

type gateway struct {
	scope, name, label, image, network, endpoint string
	args, legacyArgs                             []string
	compatibleArgs                               [][]string
}

func plan(q contracts.HAGatewayRequest) (gateway, error) {
	return (Runner{}).plan(q)
}

type renderer func([]contracts.HAApp, bool) ([]byte, error)

func gatewayArgs(q contracts.HAGatewayRequest, build renderer, drain bool) ([]string, error) {
	config, err := build(q.Apps, drain)
	if err != nil {
		return nil, err
	}
	args := []string{"--disable-hot-restart", "--concurrency", "1", "-l", "warning"}
	if drain {
		args = append(args, "--drain-time-s", "1", "--drain-strategy", "immediate")
	}
	return append(args, "--config-yaml", string(config)), nil
}

func (r Runner) plan(q contracts.HAGatewayRequest) (gateway, error) {
	if !q.ValidAt(time.Now()) {
		return gateway{}, unavailable
	}
	action := q.Action
	scope := q.App.DCS.Workspace.Scope
	q.Action, q.App.Action, q.App.DCS.Action = "check", "check", "check"
	identity, err := json.Marshal(q)
	if err != nil {
		return gateway{}, unavailable
	}
	// Keep the old unqualified container name for observations and cleanup
	// of gateways installed before per-seat routing was supported.
	endpoint := alias
	if q.PerSeat {
		endpoint += "-" + strings.ToLower(q.App.DCS.Workspace.Seat)
	}
	g := gateway{scope: scope, endpoint: endpoint, name: scope + "-" + endpoint, label: fmt.Sprintf("%x", sha256.Sum256(identity))}
	build := render
	// A single-seat installation or a smaller local pool keeps the conservative limits.
	burst := q.PerSeat && len(q.Apps) == 3 && q.App.Pool >= 8
	if r.ReadReplicas && burst {
		build = renderBurstReaders
	} else if r.ReadReplicas {
		build = renderWithReaders
	}
	g.args, err = gatewayArgs(q, build, q.PerSeat)
	if err != nil {
		return gateway{}, err
	}
	if q.PerSeat {
		g.legacyArgs, err = gatewayArgs(q, build, false)
		if err != nil {
			return gateway{}, err
		}
	}
	// Only cleanup may cross the reader-mode boundary. Retain observation
	// of pre-limit gateways until operators roll them to the new bootstrap.
	var compatible []renderer
	if action == "stop" {
		compatible = []renderer{renderLegacy, render, previousReaders, priorStaticReaders, renderWithReaders}
		if burst {
			compatible = append(compatible, renderBurstReaders)
		}
	} else if r.ReadReplicas && action == "check" {
		compatible = []renderer{previousReaders, priorStaticReaders}
		if burst {
			compatible = append(compatible, renderWithReaders)
		}
	} else if action == "check" {
		compatible = []renderer{renderLegacy}
	}
	for _, previous := range compatible {
		for _, drain := range []bool{false, true} {
			if drain && !q.PerSeat {
				continue
			}
			args, err := gatewayArgs(q, previous, drain)
			if err == nil {
				g.compatibleArgs = append(g.compatibleArgs, args)
			}
		}
	}
	return g, nil
}

func (g *gateway) environment(ctx context.Context, run command) error {
	var image struct {
		ID     string
		Config struct{ Volumes map[string]any }
	}
	raw, err := run(ctx, "image", "inspect", "--format", "{{json .}}", imageTag)
	if err != nil || json.Unmarshal(raw, &image) != nil || !strings.HasPrefix(image.ID, "sha256:") || !dockerID.MatchString(strings.TrimPrefix(image.ID, "sha256:")) || len(image.Config.Volumes) > 0 {
		return unavailable
	}
	var network struct {
		ID, Name, Driver     string
		Internal, Attachable bool
	}
	raw, err = run(ctx, "network", "inspect", "--format", "{{json .}}", g.scope)
	if err != nil || json.Unmarshal(raw, &network) != nil || network.Name != g.scope || network.ID == "" || !network.Internal || !(network.Driver == "bridge" || network.Driver == "overlay" && network.Attachable) {
		return unavailable
	}
	g.image, g.network = image.ID, network.ID
	return nil
}

func (g gateway) create() []string {
	args := []string{"container", "create", "--pull=never", "--name", g.name, "--label", owner + "=" + g.label, "--network", g.scope, "--network-alias", alias}
	if g.endpoint != alias {
		args = append(args, "--network-alias", g.endpoint)
	}
	args = append(args, "--restart=no", "--log-driver=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", user, "--entrypoint", entry, g.image)
	return append(args, g.args...)
}

// Never treat a renamed gateway as absent, or a replacement as our own.
func (g gateway) lookup(ctx context.Context, run command) (string, error) {
	var id string
	for i, filter := range []string{"name=^/" + g.name + "$", "label=" + owner + "=" + g.label} {
		out, err := run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", filter, "--format", "{{.ID}}")
		got := strings.TrimSpace(string(out))
		if err != nil || got != "" && !dockerID.MatchString(got) || i > 0 && id != got {
			return "", unavailable
		}
		id = got
	}
	return id, nil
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
		Privileged, PublishAllPorts, ReadonlyRootfs bool
		CapDrop, SecurityOpt, CapAdd, Binds         []string
		Mounts                                      []any
		Tmpfs, PortBindings                         map[string]any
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

func (g gateway) inspect(ctx context.Context, run command, id string) (container, error) {
	var c container
	raw, err := run(ctx, "container", "inspect", "--format", "{{json .}}", id)
	if err != nil || json.Unmarshal(raw, &c) != nil || c.ID != id || c.Name != "/"+g.name || c.Config.Labels[owner] != g.label || c.Path != entry || !g.acceptsArgs(c.Args) {
		return container{}, unavailable
	}
	return c, nil
}

func (g gateway) acceptsArgs(args []string) bool {
	return slices.ContainsFunc(g.compatibleArgs, func(other []string) bool { return slices.Equal(args, other) }) || slices.Equal(args, g.args) || len(g.legacyArgs) > 0 && slices.Equal(args, g.legacyArgs)
}

func (g gateway) matches(c container) bool {
	h := c.HostConfig
	n := c.NetworkSettings.Networks[g.scope]
	// Sibling gateways share a DNS alias, but no seat-specific alias.
	for _, host := range n.Aliases {
		if strings.HasPrefix(host, alias+"-") && host != g.endpoint {
			return false
		}
	}
	return c.Image == g.image && c.Config.User == user && !c.State.Paused && !c.State.Restarting && !c.State.Dead &&
		!h.Privileged && !h.PublishAllPorts && h.ReadonlyRootfs && len(h.PortBindings) == 0 && len(h.Binds) == 0 && len(h.Mounts) == 0 && len(h.Tmpfs) == 0 &&
		len(h.CapAdd) == 0 && slices.Contains(h.CapDrop, "ALL") && slices.Contains(h.SecurityOpt, "no-new-privileges") &&
		h.RestartPolicy.Name == "no" && h.LogConfig.Type == "none" && len(c.NetworkSettings.Networks) == 1 && slices.Contains(n.Aliases, alias) && slices.Contains(n.Aliases, g.endpoint) &&
		(n.NetworkID == g.network || !c.State.Running && n.NetworkID == "")
}

// Exercise both public-facing routes from inside the container, without
// exposing an Envoy admin listener or granting access to the host network.
const probe = `set -eu
for path in /rest/v1/ /functions/v1/health; do
 exec 3<>/dev/tcp/127.0.0.1/8080
 printf 'GET %s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' "$path" >&3
 read -r -t 2 proto code reason <&3
 test "$code" = 200
 exec 3>&-
done`

func gatewayProbe(apps []contracts.HAApp) string {
	paths := "/rest/v1/ /functions/v1/health"
	if slices.ContainsFunc(apps, func(a contracts.HAApp) bool { return a.Auth > 0 }) {
		paths += " /auth/v1/health"
	}
	if slices.ContainsFunc(apps, func(a contracts.HAApp) bool { return a.Storage > 0 }) {
		paths += " /storage/v1/status"
	}
	return strings.Replace(probe, "/rest/v1/ /functions/v1/health", paths, 1)
}

func apply(ctx context.Context, q contracts.HAGatewayRequest, run command) error {
	return (Runner{}).apply(ctx, q, run)
}

func (r Runner) apply(ctx context.Context, q contracts.HAGatewayRequest, run command) error {
	g, err := r.plan(q)
	if err != nil || ctx.Err() != nil {
		return unavailable
	}
	if q.Action != "stop" && g.environment(ctx, run) != nil {
		return unavailable
	}
	id, err := g.lookup(ctx, run)
	if err != nil {
		return unavailable
	}
	if id == "" {
		switch q.Action {
		case "stop", "probe":
			return nil
		case "start":
			raw, err := run(ctx, g.create()...)
			id = strings.TrimSpace(string(raw))
			if err != nil || !dockerID.MatchString(id) {
				return unavailable
			}
		default:
			return unavailable
		}
	}
	c, err := g.inspect(ctx, run, id)
	if err != nil {
		return unavailable
	}
	if q.Action == "stop" {
		if c.State.Running {
			if slices.Contains(c.Args, "--drain-strategy") {
				if err := drain(ctx, run, id); err != nil {
					return unavailable
				}
			}
			if _, err := run(ctx, "container", "stop", "--time", "10", id); err != nil {
				return unavailable
			}
		}
		_, err = run(ctx, "container", "rm", id)
		return err
	}
	if !g.matches(c) {
		return unavailable
	}
	if q.Action == "probe" {
		return nil
	}
	if q.Action == "start" && !c.State.Running {
		if _, err := run(ctx, "container", "start", id); err != nil {
			return unavailable
		}
		c, err = g.inspect(ctx, run, id)
		if err != nil || !g.matches(c) {
			return unavailable
		}
	}
	if !c.State.Running {
		return unavailable
	}
	verify, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		if _, err := run(verify, "container", "exec", id, "/usr/bin/bash", "-c", gatewayProbe(q.Apps)); err == nil {
			c, err = g.inspect(verify, run, id)
			if err != nil || !c.State.Running || !g.matches(c) {
				return unavailable
			}
			return verify.Err()
		}
		select {
		case <-verify.Done():
			return unavailable
		case <-time.After(300 * time.Millisecond):
		}
	}
}

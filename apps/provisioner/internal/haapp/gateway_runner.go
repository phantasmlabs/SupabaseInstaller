package haapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

const gatewayOwner = "io.supabase-manager.ha.lab-gateway"
const gatewayImage = "envoyproxy/envoy:v1.39.6"

var errGateway = errors.New("cannot confirm isolated HA gateway")
var errGatewayStop = errors.New("cannot confirm isolated HA gateway cleanup")

// Gateway is an ephemeral Envoy listener. It deliberately has no Compose
// project label so replica reconciliation never treats it as an application.
type Gateway struct {
	mu        sync.Mutex
	run       runtimeCommand
	id, owner string
	closed    bool
}

func StartGateway(ctx context.Context, project string) (*Gateway, error) {
	return startGateway(ctx, project, runDocker)
}

func startGateway(ctx context.Context, project string, run runtimeCommand) (*Gateway, error) {
	if !balanceProject.MatchString(project) || ctx.Err() != nil {
		return nil, errGateway
	}
	network := project + "_default"
	raw, err := run(ctx, "network", "inspect", "--format", "{{json .}}", network)
	var n struct {
		ID, Name, Driver string
		Internal         bool
		Labels           map[string]string
	}
	if err != nil || json.Unmarshal(raw, &n) != nil || !balanceDockerID.MatchString(n.ID) || n.Name != network || n.Driver != "bridge" || !n.Internal || n.Labels["com.docker.compose.project"] != project || n.Labels["com.docker.compose.network"] != "default" {
		return nil, errGateway
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	g := &Gateway{run: run, owner: project + "-" + hex.EncodeToString(nonce[:])}
	// Bind by immutable network ID. Once creation is issued, allow it to
	// settle even if the lab context expires, so cleanup can recover its ID.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	create, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	raw, err = run(create, "container", "create", "--pull=never", "--name", project+"-gateway",
		"--label", gatewayOwner+"="+g.owner, "--network", n.ID, "--network-alias", "lab-gateway",
		"--restart=no", "--log-driver=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--user", "65534:65534", "--entrypoint", "/usr/local/bin/envoy", gatewayImage,
		"--disable-hot-restart", "--concurrency", "1", "-l", "warning", "--config-yaml", GatewayConfig())
	cancel()
	fail := func() (*Gateway, error) {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer stop()
		return nil, errors.Join(errGateway, g.Stop(cleanup))
	}
	id := strings.TrimSpace(string(raw))
	if err != nil || !balanceDockerID.MatchString(id) {
		return fail()
	}
	g.id = id
	if _, err = run(ctx, "container", "start", id); err != nil {
		return fail()
	}
	raw, err = run(ctx, "container", "inspect", "--format", "{{json .}}", id)
	var c struct {
		ID         string
		State      struct{ Running bool }
		Config     struct{ Labels map[string]string }
		HostConfig struct {
			PublishAllPorts, Privileged bool
			PortBindings                map[string]json.RawMessage
		}
		NetworkSettings struct {
			Networks map[string]struct {
				NetworkID string
				Aliases   []string
			}
		}
	}
	if err != nil || json.Unmarshal(raw, &c) != nil || ctx.Err() != nil || c.ID != id || c.Config.Labels[gatewayOwner] != g.owner || !c.State.Running || c.HostConfig.PublishAllPorts || c.HostConfig.Privileged || len(c.HostConfig.PortBindings) != 0 || len(c.NetworkSettings.Networks) != 1 {
		return fail()
	}
	attached := c.NetworkSettings.Networks[network]
	if attached.NetworkID != n.ID || !slices.Contains(attached.Aliases, "lab-gateway") {
		return fail()
	}
	return g, nil
}

// Stop never removes by name. A lost create reply can be reconciled only
// through the unique label generated before the call.
func (g *Gateway) Stop(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	if g.run == nil || g.owner == "" {
		return errGatewayStop
	}
	raw, err := g.run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "label="+gatewayOwner+"="+g.owner, "--format", "{{.ID}}")
	if err != nil {
		return errGatewayStop
	}
	id := strings.TrimSpace(string(raw))
	if id != "" {
		if !balanceDockerID.MatchString(id) || g.id != "" && g.id != id {
			return errGatewayStop
		}
		if _, err := g.run(ctx, "container", "rm", "--force", id); err != nil {
			return errGatewayStop
		}
	}
	g.closed = true
	return nil
}

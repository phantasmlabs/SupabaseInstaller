package haapp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestLabGatewayLifecycle(t *testing.T) {
	project := "sbi-replicas-" + strings.Repeat("b", 32)
	name := project + "_default"
	network := strings.Repeat("c", 64)
	id := strings.Repeat("d", 64)
	for _, mode := range []string{"ok", "public", "wrong owner", "lost reply", "published", "unexpected ID", "multiple", "start failure", "network changed"} {
		t.Run(mode, func(t *testing.T) {
			var owner string
			removed := 0
			run := func(_ context.Context, a ...string) ([]byte, error) {
				switch a[0] + " " + a[1] {
				case "network inspect":
					labels := map[string]string{"com.docker.compose.project": project, "com.docker.compose.network": "default"}
					if mode == "wrong owner" {
						labels["com.docker.compose.project"] = "other"
					}
					return json.Marshal(map[string]any{"ID": network, "Name": name, "Driver": "bridge", "Internal": mode != "public", "Labels": labels})
				case "container create":
					if mode == "public" || mode == "wrong owner" {
						t.Fatal("unsafe network")
					}
					arg := func(flag string) string {
						i := slices.Index(a, flag)
						if i < 0 || i+1 >= len(a) {
							t.Fatalf("missing %s", flag)
						}
						return a[i+1]
					}
					if arg("--network") != network || arg("--network-alias") != "lab-gateway" || arg("--concurrency") != "1" || arg("--config-yaml") != GatewayConfig() || !slices.Contains(a, "--pull=never") || !slices.Contains(a, gatewayImage) || slices.Contains(a, "--publish") || slices.Contains(a, "-p") {
						t.Fatal("unexpected gateway command")
					}
					var ok bool
					owner, ok = strings.CutPrefix(arg("--label"), gatewayOwner+"=")
					if !ok || !strings.HasPrefix(owner, project+"-") {
						t.Fatal("missing independent owner")
					}
					if mode == "lost reply" {
						return nil, errors.New("lost reply")
					}
					return []byte(id), nil
				case "container start":
					if a[2] != id {
						t.Fatal("start by name")
					}
					if mode == "start failure" {
						return nil, errors.New("failed")
					}
					return nil, nil
				case "container inspect":
					actual := network
					if mode == "network changed" {
						actual = strings.Repeat("1", 64)
					}
					return json.Marshal(map[string]any{"ID": id, "Config": map[string]any{"Labels": map[string]string{gatewayOwner: owner}},
						"State": map[string]any{"Running": true}, "HostConfig": map[string]any{"PublishAllPorts": mode == "published"},
						"NetworkSettings": map[string]any{"Networks": map[string]any{name: map[string]any{"NetworkID": actual, "Aliases": []string{"lab-gateway"}}}}})
				case "container ls":
					if owner == "" || !slices.Contains(a, "label="+gatewayOwner+"="+owner) {
						t.Fatal("unscoped inventory")
					}
					if mode == "unexpected ID" {
						return []byte(strings.Repeat("a", 64)), nil
					}
					if mode == "multiple" {
						return []byte(id + "\n" + id), nil
					}
					return []byte(id), nil
				case "container rm":
					if !slices.Equal(a, []string{"container", "rm", "--force", id}) {
						t.Fatal("unowned cleanup")
					}
					removed++
					return nil, nil
				}
				t.Fatal("unexpected Docker call")
				return nil, nil
			}
			g, err := startGateway(t.Context(), project, run)
			switch mode {
			case "ok":
				if err != nil || g.Stop(t.Context()) != nil || g.Stop(t.Context()) != nil || removed != 1 {
					t.Fatal("gateway lifecycle", err)
				}
			case "multiple", "unexpected ID":
				if err != nil || g.Stop(t.Context()) == nil || removed != 0 {
					t.Fatal("ambiguous ownership")
				}
			case "public", "wrong owner":
				if err == nil || removed != 0 {
					t.Fatal("accepted wrong network")
				}
			default:
				if err == nil || removed != 1 {
					t.Fatal("did not reconcile failure")
				}
			}
		})
	}
	if _, err := startGateway(t.Context(), "arbitrary", nil); err == nil {
		t.Fatal("accepted arbitrary project")
	}
}

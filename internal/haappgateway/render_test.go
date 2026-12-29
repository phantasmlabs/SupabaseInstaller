package haappgateway

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func placements() []contracts.HAApp {
	a := contracts.HAApp{ID: strings.Repeat("1", 32), ServerID: strings.Repeat("2", 32),
		PrimaryID: strings.Repeat("3", 32), SeedID: strings.Repeat("4", 32), DCSID: strings.Repeat("5", 32),
		WorkspaceID: strings.Repeat("6", 32), ManifestSHA256: strings.Repeat("7", 64), SystemID: "123456789",
		Seat: "A", NodeID: "node-a", Rest: 1, Functions: 1, State: "running"}
	c := a
	c.ID, c.Seat, c.NodeID, c.Rest = strings.Repeat("8", 32), "C", "node-c", 2
	return []contracts.HAApp{a, c}
}

func TestRenderOrderAndRoutes(t *testing.T) {
	apps := placements()
	raw, err := Render(apps)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(apps)
	again, err := Render(apps)
	if err != nil || !bytes.Equal(raw, again) || apps[0].Seat != "C" {
		t.Fatal("render must be deterministic and leave input unchanged")
	}
	if bytes.Contains(raw, []byte(apps[0].ID)) || bytes.Contains(raw, []byte("x-lab-upstream")) {
		t.Fatal("receipt or test metadata exposed")
	}
	var root object
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	if len(root) != 1 {
		t.Fatal("unexpected bootstrap field")
	}
	res := root["static_resources"].(object)
	one := func(v any) object {
		t.Helper()
		arr := v.([]any)
		if len(arr) != 1 {
			t.Fatalf("want one entry, got %d", len(arr))
		}
		return arr[0].(object)
	}
	listener := one(res["listeners"])
	if listener["address"].(object)["socket_address"].(object)["port_value"] != float64(8080) {
		t.Fatal("incorrect listener")
	}
	manager := one(one(listener["filter_chains"])["filters"])["typed_config"].(object)
	routes := one(manager["route_config"].(object)["virtual_hosts"])["routes"].([]any)
	clusters := res["clusters"].([]any)
	if len(routes) != 2 || len(clusters) != 2 {
		t.Fatal("unexpected routes or clusters")
	}
	for i, want := range []struct {
		name, probe string
		port        float64
		hosts       []string
	}{
		{"rest", "/", 3000, []string{"rest-a-1", "rest-c-1", "rest-c-2"}},
		{"functions", "/health", 9000, []string{"functions-a-1", "functions-c-1"}},
	} {
		r := routes[i].(object)
		action := r["route"].(object)
		if r["match"].(object)["prefix"] != "/"+want.name+"/v1/" || action["cluster"] != want.name || action["prefix_rewrite"] != "/" || action["retry_policy"] != nil {
			t.Fatal("unexpected route", r)
		}
		c := clusters[i].(object)
		if c["name"] != want.name || c["type"] != "STRICT_DNS" || c["lb_policy"] != "ROUND_ROBIN" || c["common_lb_config"].(object)["healthy_panic_threshold"].(object)["value"] != float64(0) {
			t.Fatal("unsafe upstream policy")
		}
		if one(c["health_checks"])["http_health_check"].(object)["path"] != want.probe {
			t.Fatal("wrong probe")
		}
		up := one(c["load_assignment"].(object)["endpoints"])["lb_endpoints"].([]any)
		if len(up) != len(want.hosts) {
			t.Fatal("incorrect replica count")
		}
		for j, name := range want.hosts {
			sock := up[j].(object)["endpoint"].(object)["address"].(object)["socket_address"].(object)
			if sock["address"] != name || sock["port_value"] != want.port {
				t.Fatal("invalid upstream", sock)
			}
		}
	}
}

func TestPlacementValidation(t *testing.T) {
	if _, err := Render(nil); err == nil {
		t.Fatal("empty selection")
	}
	if _, err := Render(placements()[1:]); err != nil {
		t.Fatal("non-writer seat", err)
	}
	for name, change := range map[string]func(*contracts.HAApp){
		"duplicate seat":      func(a *contracts.HAApp) { a.Seat = "A" },
		"invalid seat":        func(a *contracts.HAApp) { a.Seat = "D" },
		"duplicate node":      func(a *contracts.HAApp) { a.NodeID = "node-a" },
		"duplicate operation": func(a *contracts.HAApp) { a.ID = placements()[0].ID },
		"wrong project":       func(a *contracts.HAApp) { a.ServerID = strings.Repeat("9", 32) },
		"wrong database":      func(a *contracts.HAApp) { a.SystemID = "123" },
		"wrong primary":       func(a *contracts.HAApp) { a.PrimaryID = strings.Repeat("9", 32) },
		"wrong manifest":      func(a *contracts.HAApp) { a.ManifestSHA256 = strings.Repeat("9", 64) },
		"wrong workspace":     func(a *contracts.HAApp) { a.WorkspaceID = strings.Repeat("9", 32) },
		"stopping":            func(a *contracts.HAApp) { a.State = "stopping" },
		"no rest":             func(a *contracts.HAApp) { a.Rest = 0 },
		"excess functions":    func(a *contracts.HAApp) { a.Functions = 101 },
	} {
		apps := placements()
		change(&apps[1])
		if out, err := Render(apps); err == nil || len(out) != 0 {
			t.Fatal("accepted", name)
		}
	}
}

func TestPrivateServiceRoutes(t *testing.T) {
	rows := placements()
	rows[0].Auth = 2
	rows[1].Storage = 1
	rows[1].StorageBackendSHA256 = strings.Repeat("9", 64)
	config, err := Render(rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"auth-a-2", "storage-c-1", "/auth/v1/", "/storage/v1/", "/status"} {
		if !bytes.Contains(config, []byte(s)) {
			t.Fatal("route missing", s)
		}
	}
	if bytes.Contains(config, []byte("auth-c-1")) || bytes.Contains(config, []byte("storage-a-1")) {
		t.Fatal("unplanned route")
	}
}

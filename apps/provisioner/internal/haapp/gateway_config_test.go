package haapp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"testing"
	"time"
)

func TestGatewayConfigEnvoy(t *testing.T) {
	if os.Getenv("HA_APP_ENVOY_VALIDATE") != "1" {
		t.Skip("set HA_APP_ENVOY_VALIDATE=1 for local Envoy validation")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none", "--entrypoint", "/usr/local/bin/envoy", "envoyproxy/envoy:v1.39.6", "--mode", "validate", "--config-yaml", GatewayConfig()).CombinedOutput()
	if err != nil {
		t.Fatalf("Envoy configuration rejected: %v: %s", err, out)
	}
}

func TestGatewayConfigPolicy(t *testing.T) {
	type obj = map[string]any
	var doc obj
	if err := json.Unmarshal([]byte(GatewayConfig()), &doc); err != nil {
		t.Fatal(err)
	}
	list := func(parent obj, key string, want int) []any {
		t.Helper()
		a, ok := parent[key].([]any)
		if !ok || len(a) != want {
			t.Fatalf("expected %d %s, got %v", want, key, parent[key])
		}
		return a
	}
	one := func(parent obj, key string) obj {
		t.Helper()
		return list(parent, key, 1)[0].(obj)
	}
	resources := doc["static_resources"].(obj)
	if len(doc) != 1 {
		t.Fatal("unexpected top-level bootstrap fields")
	}
	listener := one(resources, "listeners")
	if !reflect.DeepEqual(listener["address"], obj{"socket_address": obj{"address": "0.0.0.0", "port_value": float64(8080)}}) {
		t.Fatal("unexpected listener address")
	}
	manager := one(one(listener, "filter_chains"), "filters")["typed_config"].(obj)
	host := one(manager["route_config"].(obj), "virtual_hosts")
	routes := list(host, "routes", 2)
	clusters := list(resources, "clusters", 2)
	for i, s := range []struct {
		name, path, rewrite string
		port                float64
	}{{"rest", "/rest/", "/", 3000}, {"functions", "/functions/health", "/health", 9000}} {
		route := routes[i].(obj)
		match := route["match"].(obj)
		if match["path"] != s.path || !reflect.DeepEqual(one(match, "headers"), obj{"name": ":method", "string_match": obj{"exact": "GET"}}) {
			t.Fatal("unexpected request match", match)
		}
		target := route["route"].(obj)
		if target["cluster"] != s.name || target["prefix_rewrite"] != s.rewrite {
			t.Fatal("unexpected route", target)
		}
		header := one(route, "response_headers_to_add")
		if !reflect.DeepEqual(header["header"], obj{"key": "x-lab-upstream", "value": "%UPSTREAM_HOST%"}) || header["append_action"] != "OVERWRITE_IF_EXISTS_OR_ADD" {
			t.Fatal("unreliable routing evidence", header)
		}
		cluster := clusters[i].(obj)
		if cluster["name"] != s.name || cluster["type"] != "STRICT_DNS" || cluster["lb_policy"] != "ROUND_ROBIN" || cluster["dns_lookup_family"] != "V4_ONLY" || cluster["dns_refresh_rate"] != "1s" {
			t.Fatal("unexpected discovery policy", s.name)
		}
		endpoint := one(one(cluster["load_assignment"].(obj), "endpoints"), "lb_endpoints")["endpoint"].(obj)
		if !reflect.DeepEqual(endpoint["address"], obj{"socket_address": obj{"address": s.name, "port_value": s.port}}) {
			t.Fatal("unexpected backend", endpoint)
		}
		if cluster["common_lb_config"].(obj)["healthy_panic_threshold"].(obj)["value"] != float64(0) || cluster["close_connections_on_host_health_failure"] != true {
			t.Fatal("unhealthy backend fallback", s.name)
		}
		health := one(cluster, "health_checks")
		check := health["http_health_check"].(obj)
		if check["path"] != s.rewrite || !reflect.DeepEqual(one(check, "expected_statuses"), obj{"start": float64(200), "end": float64(201)}) || health["interval"] != "1s" || health["no_traffic_interval"] != "1s" {
			t.Fatal("unexpected readiness probe", health)
		}
	}
}

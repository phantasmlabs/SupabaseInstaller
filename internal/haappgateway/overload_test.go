package haappgateway

import (
	"slices"
	"testing"
)

func TestRESTCircuitBreakers(t *testing.T) {
	for _, name := range []string{"rest", "rest-ro"} {
		for n := 1; n <= 300; n++ {
			c := cluster(name, "/", make([]object, n))
			if (c["lb_policy"] == "LEAST_REQUEST") != (name == "rest-ro") {
				t.Fatal("unexpected routing policy")
			}
			thresholds := c["circuit_breakers"].(object)["thresholds"].([]object)
			if len(thresholds) != 2 {
				t.Fatal("missing priority")
			}
			active, pending, retries := 12, 4, 0
			if name == "rest-ro" {
				active, pending, retries = 20, 8, min(n, 3)
			}
			for i, b := range thresholds {
				if b["priority"] != []string{"DEFAULT", "HIGH"}[i] || b["max_connections"] != active*min(n, 3) || b["max_requests"] != active*min(n, 3) || b["max_pending_requests"] != pending*min(n, 3) || b["max_retries"] != retries {
					t.Fatalf("unexpected %s budget: %v", name, b)
				}
			}
		}
	}
	if _, ok := cluster("functions", "/health", nil)["circuit_breakers"]; ok {
		t.Fatal("non-REST cluster changed")
	}
}

func TestGatewayBootstrapUpgrade(t *testing.T) {
	for _, perSeat := range []bool{false, true} {
		q := gatewayRequest(t)
		q.PerSeat = perSeat
		old, err := gatewayArgs(q, renderLegacy, perSeat)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := plan(q)
		if err != nil {
			t.Fatal(err)
		}
		readers := Runner{ReadReplicas: true}
		read, err := readers.plan(q)
		if err != nil {
			t.Fatal(err)
		}
		if writer.acceptsArgs(old) || read.acceptsArgs(old) || writer.acceptsArgs(read.args) || read.acceptsArgs(writer.args) {
			t.Fatal("start accepted incompatible configuration")
		}
		q.Action = "check"
		check, err := plan(q)
		if err != nil || !check.acceptsArgs(old) || check.acceptsArgs(read.args) {
			t.Fatal("legacy check", err)
		}
		for _, r := range []Runner{{}, readers} {
			stop, err := r.plan(stopping(q))
			if err != nil || !stop.acceptsArgs(old) || !stop.acceptsArgs(read.args) || !stop.acceptsArgs(writer.args) || stop.acceptsArgs(append(slices.Clone(old), "extra")) {
				t.Fatal("cleanup must recognize only known configurations", err)
			}
		}
	}
}

func TestReaderRuntimeUpgrade(t *testing.T) {
	for _, drain := range []bool{false, true} {
		q := gatewayRequest(t)
		q.PerSeat = drain
		for _, build := range []renderer{previousReaders, priorStaticReaders} {
			old, err := gatewayArgs(q, build, drain)
			if err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{"start", "check", "stop"} {
				req := q
				req.Action = action
				if action == "stop" {
					req = stopping(q)
				}
				for _, read := range []bool{true, false} {
					g, err := (Runner{ReadReplicas: read}).plan(req)
					if err != nil {
						t.Fatal(action, err)
					}
					if g.acceptsArgs(old) != (action == "stop" || read && action == "check") {
						t.Fatalf("old bootstrap accepted incorrectly for %s readers=%t", action, read)
					}
				}
			}
		}
	}
}

func TestAdaptiveAdmissionOnlyForReads(t *testing.T) {
	for seats := 1; seats <= 3; seats++ {
		routes := []object{readRoute(), route("rest"), route("functions"), route("storage"), route("auth")}
		manager := object{"http_filters": []object{{"name": "envoy.filters.http.router"}}}
		adaptiveReaders.budget().addReadAdmission(manager, routes, seats)
		filters := manager["http_filters"].([]object)
		if len(filters) != 2 || filters[0]["name"] != adaptiveFilter || filters[1]["name"] != "envoy.filters.http.router" {
			t.Fatal("admission must precede the router")
		}
		cfg := filters[0]["typed_config"].(object)["gradient_controller_config"].(object)
		floor := cfg["min_rtt_calc_params"].(object)["min_concurrency"].(int)
		ceil := cfg["concurrency_limit_params"].(object)["max_concurrency_limit"].(int)
		hard := cluster("rest-ro", "/", make([]object, seats))["circuit_breakers"].(object)["thresholds"].([]object)[0]
		active := hard["max_requests"].(int)
		if floor < active || floor >= ceil || ceil <= active || ceil > active+hard["max_pending_requests"].(int) {
			t.Fatal("invalid admission range", floor, ceil)
		}
		if routes[0]["typed_per_filter_config"] != nil {
			t.Fatal("read admission unexpectedly disabled")
		}
		for _, r := range routes[1:] {
			if r["typed_per_filter_config"].(object)[adaptiveFilter].(object)["disabled"] != true {
				t.Fatal("non-reader subject to adaptive admission")
			}
		}
	}
}

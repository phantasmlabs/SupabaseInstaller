package haappgateway

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func burstRequest(t *testing.T) contracts.HAGatewayRequest {
	q := gatewayRequest(t)
	q.App.Pool = 8
	q.PerSeat = true
	b := q.Apps[0]
	b.ID, b.Seat, b.NodeID = strings.Repeat("b", 32), "B", "node-b"
	q.Apps = append(q.Apps[:1], b, q.Apps[1])
	q.Apps[2].Rest = 1
	return q
}

func TestBurstUpgrade(t *testing.T) {
	q := burstRequest(t)
	r := Runner{ReadReplicas: true}
	old, err := gatewayArgs(q, renderWithReaders, true)
	if err != nil {
		t.Fatal(err)
	}
	newPlan, err := r.plan(q)
	if err != nil || newPlan.acceptsArgs(old) {
		t.Fatal("must rebuild", err)
	}
	q.Action = "check"
	check, err := r.plan(q)
	if err != nil || !check.acceptsArgs(old) || !check.acceptsArgs(newPlan.args) {
		t.Fatal("upgrade observation", err)
	}
	for _, runner := range []Runner{r, {}} {
		stop, err := runner.plan(stopping(q))
		if err != nil || !stop.acceptsArgs(old) || !stop.acceptsArgs(newPlan.args) {
			t.Fatal("cleanup", err)
		}
	}
	q.Action = "start"
	for _, small := range []bool{true, false} {
		req := q
		if small {
			req.App.Pool = 7
		} else {
			req.PerSeat = false
		}
		g, err := r.plan(req)
		want, e := gatewayArgs(req, renderWithReaders, req.PerSeat)
		if err != nil || e != nil || !g.acceptsArgs(want) {
			t.Fatal("unexpected larger read budget", err, e)
		}
	}
}

func TestBurstOnlyChangesReadLimits(t *testing.T) {
	q := burstRequest(t)
	config := func(build renderer) object {
		raw, err := build(q.Apps, true)
		if err != nil {
			t.Fatal(err)
		}
		var cfg object
		if err = json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg["static_resources"].(object)
	}
	old, next := config(renderWithReaders), config(renderBurstReaders)
	for _, raw := range old["clusters"].([]any) {
		c := raw.(object)
		if c["name"] != "rest-ro" {
			continue
		}
		for _, v := range c["circuit_breakers"].(object)["thresholds"].([]any) {
			x := v.(object)
			x["max_connections"], x["max_requests"], x["max_pending_requests"] = 120.0, 120.0, 72.0
		}
	}
	listener := old["listeners"].([]any)[0].(object)
	http := listener["filter_chains"].([]any)[0].(object)["filters"].([]any)[0].(object)["typed_config"].(object)
	gradient := http["http_filters"].([]any)[0].(object)["typed_config"].(object)["gradient_controller_config"].(object)
	gradient["min_rtt_calc_params"].(object)["min_concurrency"] = 129.0
	gradient["concurrency_limit_params"].(object)["max_concurrency_limit"] = 168.0
	if !reflect.DeepEqual(old, next) {
		t.Fatal("unexpected change to routes, retries or non-reader budgets")
	}
}

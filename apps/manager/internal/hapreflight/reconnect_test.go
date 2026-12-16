package hapreflight

import (
	"bytes"
	"encoding/json"
	"testing"

	"supabase-manager/internal/contracts"
)

func expectPoolReconnect(t *testing.T, loss contracts.HADomainLoss, capacity, slots, waves int) {
	t.Helper()
	want := contracts.HAPoolReconnect{SurvivingCapacity: capacity, OverlapSlots: slots, Waves: waves}
	if loss.PoolReconnect == nil || *loss.PoolReconnect != want {
		t.Fatalf("loss of %s: got %+v, want %+v", loss.Domain, loss.PoolReconnect, want)
	}
}

func TestReconnectFixedPlanAndBackendReserves(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		limit, ops, reconnect, batch, waves int
		issue                               string
	}{
		{"fixed template", 250, 10, 15, 15, 15, ""},
		{"one free slot", 237, 10, 15, 15, 15, ""},
		{"exact budget", 236, 10, 15, 0, 0, "database_budget"},
		{"overdrawn", 235, 10, 15, 0, 0, "database_budget"},
		{"missing operations", 250, 9, 15, 0, 0, "reserves"},
		{"missing reconnect", 250, 10, 0, 0, 0, "reserves"},
		{"serial", 250, 10, 1, 1, 211, ""},
		{"one batch", 433, 10, 211, 211, 1, ""},
		{"excess allowance", 600, 10, 300, 211, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, p := fixture()
			p.Budget.MaxConnections, p.Budget.Operations, p.Budget.Reconnect = tc.limit, tc.ops, tc.reconnect
			before, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			var codes []string
			if tc.issue != "" {
				codes = append(codes, tc.issue)
			}
			r := check(t, s, p, codes...)
			if len(r.Issues) != len(codes) {
				t.Fatalf("estimate changed eligibility: %+v", r.Issues)
			}
			after, err := json.Marshal(p)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("estimate mutated the plan")
			}
			want := contracts.HAReconnectPlan{BackendPeak: 211, BackendBatch: tc.batch, BackendWaves: tc.waves, PoolPeak: 132}
			if r.ReconnectPlan == nil || *r.ReconnectPlan != want {
				t.Fatalf("got %+v, want %+v", r.ReconnectPlan, want)
			}
			if len(r.DomainLoss) != 3 {
				t.Fatal("missing failure domain")
			}
			for _, loss := range r.DomainLoss {
				expectPoolReconnect(t, loss, 200, 68, 2)
			}
		})
	}
}

func TestPoolReconnectRespectsOverlapAndZeroDemand(t *testing.T) {
	for _, tc := range []struct {
		name               string
		peak, slots, waves int
	}{
		{"no pool clients", 0, 0, 0},
		{"surplus exceeds demand", 60, 60, 1},
		{"exact waves", 150, 50, 3},
		{"needs a final partial wave", 151, 49, 4},
		{"one spare slot", 199, 1, 199},
		{"no overlap", 200, 0, 0},
		{"client deficit", 201, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, p := fixture()
			p.Budget.MaxConnections = 400
			p.Budget.ExternalClients = tc.peak
			// Keep all functions clients off the pool for this boundary test.
			p.Services[4].Path = "direct"
			r := check(t, s, p)
			if r.ReconnectPlan.PoolPeak != tc.peak {
				t.Fatal("unexpected client load")
			}
			for _, loss := range r.DomainLoss {
				if loss.PoolMargin != 200-tc.peak {
					t.Fatal("original pool margin changed")
				}
				expectPoolReconnect(t, loss, 200, tc.slots, tc.waves)
			}
			if tc.peak == 200 && len(r.Issues) != 0 {
				t.Fatalf("a zero overlap allowance blocked an exact fit: %v", r.Issues)
			}
		})
	}
}

func TestPoolReconnectUsesSurvivingServingReplicas(t *testing.T) {
	s, a, p := fixture()
	p.Services[5].Replicas = [3]int{3, 1, 1}
	p.Services[5].Surge = 4
	p.Budget.MaxConnections = 600
	p.Budget.ExternalClients = 149
	r := check(t, s, p)
	// 149 external clients + (3 Functions replicas + 1 surge) * 8.
	if r.ReconnectPlan.PoolPeak != 181 || len(r.DomainLoss) != 3 {
		t.Fatal("incorrect pooled peak")
	}
	expectPoolReconnect(t, r.DomainLoss[0], 200, 19, 10)
	expectPoolReconnect(t, r.DomainLoss[1], 400, 181, 1)
	expectPoolReconnect(t, r.DomainLoss[2], 400, 181, 1)
	// An offline seat never contributes capacity, even in another domain.
	a.data[2].Online = false
	r = check(t, s, p, "node_offline", "quorum")
	expectPoolReconnect(t, r.DomainLoss[0], 100, 0, 0)
	expectPoolReconnect(t, r.DomainLoss[1], 300, 0, 0)
	expectPoolReconnect(t, r.DomainLoss[2], 400, 181, 1)
}

func TestPoolReconnectRequiresQuorumAndBothSQLRoutes(t *testing.T) {
	for _, scenario := range []string{"sql", "writer", "quorum", "http only"} {
		t.Run(scenario, func(t *testing.T) {
			s, a, p := fixture()
			p.Budget.MaxConnections = 400
			p.Services[5].Replicas = [3]int{2, 2, 2}
			if scenario == "quorum" {
				a.data[1].FailureDomain = "zone-a"
				r := check(t, s, p, "domains", "quorum")
				expectPoolReconnect(t, r.DomainLoss[0], 200, 0, 0)
				expectPoolReconnect(t, r.DomainLoss[1], 400, 132, 1)
				return
			}
			for i := 1; i < len(p.Members); i++ {
				switch scenario {
				case "sql":
					p.Members[i].SQL = false
				case "writer":
					p.Members[i].Writer = false
				case "http only":
					p.Members[i].HTTP = false
				}
			}
			r := check(t, s, p, "ingress_loss")
			if scenario == "http only" {
				expectPoolReconnect(t, r.DomainLoss[0], 400, 132, 1)
			} else {
				expectPoolReconnect(t, r.DomainLoss[0], 400, 0, 0)
			}
			expectPoolReconnect(t, r.DomainLoss[1], 400, 132, 1)
		})
	}
}

func TestPoolReconnectCannotUseAnEmptySQLListener(t *testing.T) {
	s, _, p := fixture()
	p.Budget.MaxConnections = 400
	p.Services[5].Replicas = [3]int{2, 0, 2}
	p.Members[2].SQL = false
	// Losing A leaves B's nominal SQL listener with no local upstream.
	// C still contributes capacity, but it provides no SQL listener.
	r := check(t, s, p, "ingress_replica", "ingress_loss")
	if r.DomainLoss[0].SQL != 0 || r.DomainLoss[0].PoolMargin != 68 {
		t.Fatal("incorrect post-loss listener or client capacity")
	}
	expectPoolReconnect(t, r.DomainLoss[0], 200, 0, 0)
}

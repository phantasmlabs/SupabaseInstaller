package hapreflight

import (
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haedge"
)

func TestAutoscalePolicy(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	if p, e := ReadAutoscalePolicy(get); e != nil || p.Server != "" {
		t.Fatal(p, e)
	}
	env["HA_AUTOSCALE_REST_RPS"] = "80"
	if _, e := ReadAutoscalePolicy(get); e == nil {
		t.Fatal("missing edge")
	}
	env["HA_AUTOSCALE_SERVER"] = strings.Repeat("a", 32)
	env["HA_EDGE_DIR"] = "/edge"
	if p, e := ReadAutoscalePolicy(get); e != nil || p.Rest != 80 || p.Functions != 0 {
		t.Fatal(p, e)
	}
	env["HA_AUTOSCALE_FUNCTIONS_RPS"] = "-1"
	if _, e := ReadAutoscalePolicy(get); e == nil {
		t.Fatal("invalid target")
	}
}

func TestAutoscaleWindows(t *testing.T) {
	layout := ScaleBatch{EdgeCount: 2, Seats: []ScaleMember{{"A", strings.Repeat("a", 32), 1, 1}, {"C", strings.Repeat("b", 32), 1, 1}}}
	p := AutoscalePolicy{Rest: 100, Functions: 50}
	loads := []haedge.LoadSnapshot{{Epoch: 1}, {Epoch: 2}}
	var h autoscaleHistory
	now := time.Now()
	observe := func(rps, err uint64) [2]int {
		now = now.Add(autoInterval)
		for i := range loads {
			loads[i].Rest.Success += rps * 10
			loads[i].Rest.Failed += err
		}
		return h.observe(now, p, layout, loads)
	}
	for range 3 {
		if d := observe(110, 0); d != [2]int{} {
			t.Fatal(d)
		}
	}
	if d := observe(110, 0); d != [2]int{1, 0} {
		t.Fatal("aggregate", d)
	}
	if d := observe(120, 100); d != [2]int{} {
		t.Fatal("overload", d)
	}
	for range 3 {
		if d := observe(110, 0); d != [2]int{} {
			t.Fatal("failure reset", d)
		}
	}
	loads[1].Epoch++
	if d := observe(110, 0); d != [2]int{} {
		t.Fatal("edge restart", d)
	}
	for range 11 {
		if d := observe(0, 0); d != [2]int{} {
			t.Fatal("premature shrink", d)
		}
	}
	if d := observe(0, 0); d != [2]int{-1, -1} {
		t.Fatal("shrink", d)
	}
	h.next = now.Add(autoCooldown)
	for range 5 {
		if d := observe(200, 0); d != [2]int{} {
			t.Fatal("cooldown", d)
		}
	}
}

func TestAutoscaleDrainSafety(t *testing.T) {
	src, _ := newRolloutFixture()
	var server contracts.HAServer
	live := map[string]contracts.HAGateway{}
	current := ScaleBatch{EdgeCount: 1}
	for i, g := range src.gates {
		server.Members[i] = contracts.HAServerMember{Seat: g.Seat, Replicas: map[string]int{"postgrest": 3, "functions": 2}}
		g.Apps = []contracts.HAApp{{Seat: g.Seat, ServerID: g.ServerID, PrimaryID: g.PrimaryID, State: "running", Rest: 2, Functions: 2}}
		live[g.Seat] = g
		current.Seats = append(current.Seats, ScaleMember{g.Seat, g.ID, 2, 2})
	}
	services := []contracts.HAServicePlan{{Name: "gateway", MinimumReady: 2}, {Name: "postgrest", MinimumReady: 4}, {Name: "functions", MinimumReady: 3}}
	if _, ok := autoTarget(current, [2]int{-1, 0}, server, live, services); ok {
		t.Fatal("lost N-1")
	}
	if _, ok := autoTarget(current, [2]int{0, 1}, server, live, services); ok {
		t.Fatal("over reserved maximum")
	}
	next, ok := autoTarget(current, [2]int{1, 0}, server, live, services)
	if !ok || next.Seats[0].Rest != 3 || next.Seats[1].Rest != 2 || current.Seats[0].Rest != 2 {
		t.Fatal(next)
	}
	if next, ok := autoTarget(current, [2]int{0, -1}, server, live, services); !ok || next.Seats[0].Functions != 1 {
		t.Fatal(next)
	}
	f := &scaleFixture{live: live, held: &mockEdge{}}
	if err := walkScale(t.Context(), "server", next, f, f.held, services, func() (map[string]contracts.HAGateway, error) { return live, nil }, f.replace); err != nil || f.checkpoint != (store.ScaleCheckpoint{}) || f.held.Held() != "" || f.live["A"].Apps[0].Rest != 3 || !slices.Equal(f.history, []string{"drain A", "start A"}) {
		t.Fatal(err, f.history)
	}
}

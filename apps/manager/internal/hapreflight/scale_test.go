package hapreflight

import (
	"context"
	"errors"
	"slices"
	"testing"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type scaleFixture struct {
	checkpoint store.ScaleCheckpoint
	live       map[string]contracts.HAGateway
	held       *mockEdge
	history    []string
	fail       string
}

func (f *scaleFixture) HAScale(context.Context, string) (store.ScaleCheckpoint, error) {
	return f.checkpoint, nil
}
func (f *scaleFixture) CommitHAScale(_ context.Context, _ string, before, after store.ScaleCheckpoint, _ []contracts.HAGateway, _ bool) error {
	if f.checkpoint != before {
		return store.ErrHAConflict
	}
	if after.Drained && !before.Drained {
		if f.held.Held() != after.Held {
			return ErrRolloutEdge
		}
		delete(f.live, after.Held)
		f.history = append(f.history, "drain "+after.Held)
	}
	f.checkpoint = after
	return nil
}
func (f *scaleFixture) replace(m ScaleMember, c store.ScaleCheckpoint, peers []contracts.HAGateway) error {
	if len(peers) != 2 || !c.Drained || f.held.Held() != m.Seat {
		return store.ErrHAConflict
	}
	f.history = append(f.history, "start "+m.Seat)
	if m.Seat == f.fail {
		return ErrAppFailed
	}
	f.live[m.Seat] = contracts.HAGateway{ID: "new-" + m.Gateway, Seat: m.Seat, PrimaryID: "primary", ServerID: "server", State: "running", LocalOnly: true, Apps: []contracts.HAApp{{Seat: m.Seat, ServerID: "server", PrimaryID: "primary", State: "running", Rest: m.Rest, Functions: m.Functions}}}
	return nil
}
func TestScaleRecoveryAndCapacity(t *testing.T) {
	src, _ := newRolloutFixture()
	b := ScaleBatch{EdgeCount: 1}
	f := &scaleFixture{live: map[string]contracts.HAGateway{}, held: &mockEdge{}}
	for _, g := range src.gates {
		g.Apps = []contracts.HAApp{{Seat: g.Seat, ServerID: g.ServerID, PrimaryID: g.PrimaryID, State: "running", Rest: 2, Functions: 2}}
		f.live[g.Seat] = g
		b.Seats = append(b.Seats, ScaleMember{g.Seat, g.ID, 1, 2})
	}
	if !b.valid() {
		t.Fatal("invalid request")
	}
	services := []contracts.HAServicePlan{{Name: "gateway", MinimumReady: 2}, {Name: "postgrest", MinimumReady: 3}, {Name: "functions", MinimumReady: 3}}
	run := func() error {
		return walkScale(t.Context(), "server", b, f, f.held, services, func() (map[string]contracts.HAGateway, error) { return f.live, nil }, f.replace)
	}
	if err := run(); !errors.Is(err, ErrRolloutCapacity) || len(f.history) > 0 || f.checkpoint.Request != "" {
		t.Fatal(err, f.history)
	}
	b.Seats[1].Rest = 3
	b.Seats[2].Rest = 2
	f.fail = "B"
	if err := run(); !errors.Is(err, ErrAppFailed) || f.held.held != "B" || !f.checkpoint.Drained {
		t.Fatal(err, f.history)
	}
	b.Seats[1].Functions++
	if err := run(); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("changed retry", err)
	}
	b.Seats[1].Functions--
	f.fail = ""
	if err := run(); err != nil || f.held.held != "" || f.checkpoint.Request != "" || !slices.Equal(f.history, []string{"drain A", "start A", "drain B", "start B", "start B"}) {
		t.Fatal(err, f.history)
	}
	if err := run(); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("replayed stale gateway", err)
	}
}

func TestScaleOrderExpandsBeforeShrinking(t *testing.T) {
	src, _ := newRolloutFixture()
	live := map[string]contracts.HAGateway{}
	var goals []ScaleMember
	for i, g := range src.gates {
		n := 1
		if i == 0 {
			n = 3
		}
		g.Apps = []contracts.HAApp{{Seat: g.Seat, ServerID: g.ServerID, PrimaryID: g.PrimaryID, State: "running", Rest: n, Functions: n}}
		live[g.Seat] = g
		goals = append(goals, ScaleMember{g.Seat, g.ID, 2, 2})
	}
	services := []contracts.HAServicePlan{{Name: "gateway", MinimumReady: 2}, {Name: "postgrest", MinimumReady: 3}, {Name: "functions", MinimumReady: 3}}
	order, ok := scaleOrder(live, goals, services)
	if !ok || len(order) != 3 || order[0].Seat == "A" || live["A"].Apps[0].Rest != 3 {
		t.Fatal(order, live)
	}
}

func TestScaleRejectsIdentityAndPlanDrift(t *testing.T) {
	a := ScaleMember{"A", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 1, 1}
	b := ScaleMember{"B", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 1, 1}
	for _, edit := range []func(*ScaleBatch){
		func(b *ScaleBatch) { b.EdgeCount = 0 }, func(b *ScaleBatch) { b.EdgeCount = 3 },
		func(b *ScaleBatch) { b.Seats[1].Gateway = a.Gateway }, func(b *ScaleBatch) { b.Seats[1].Rest = 0 },
		func(b *ScaleBatch) { b.Seats[1].Seat = "D" }, func(b *ScaleBatch) { b.Seats[1].Functions = 101 },
	} {
		plan := ScaleBatch{1, []ScaleMember{a, b}}
		edit(&plan)
		if plan.valid() {
			t.Fatal("bad plan accepted", plan)
		}
	}
	f := &scaleFixture{held: &mockEdge{held: "A"}}
	err := walkScale(t.Context(), "server", ScaleBatch{1, []ScaleMember{a, b}}, f, f.held, nil, func() (map[string]contracts.HAGateway, error) { return nil, nil }, nil)
	if !errors.Is(err, ErrRolloutEdge) || len(f.held.actions) > 0 {
		t.Fatal("adopted unknown drain", err)
	}
}

package hapooler

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"
)

func plannedMove() Move {
	return Move{TenantID: "7bbfc420-ac92-4453-a100-a00418a4cec5", From: Endpoint{"127.0.0.1", 15432}, To: Endpoint{"localhost", 15432}, Replicas: []string{"a", "b"}}
}

type poolHarness struct {
	t               *testing.T
	plan            Move
	calls           []string
	fail            int
	observations    int
	change          func(int, []Observation) []Observation
	stopped, closed bool
	target          Endpoint
	eval            func(Endpoint, []byte, map[string]string)
}

func (f *poolHarness) record(action string) error {
	f.calls = append(f.calls, action)
	if len(f.calls) == f.fail {
		return errors.New("private backend response")
	}
	return nil
}
func (f *poolHarness) Isolate(context.Context) error { f.closed = true; return f.record("isolate") }
func (f *poolHarness) Stop(context.Context) error    { f.stopped = true; return f.record("stop") }
func (f *poolHarness) Start(_ context.Context, e Endpoint) error {
	f.stopped = false
	f.target = e
	return f.record("start")
}
func (f *poolHarness) Restore(context.Context) error { f.closed = false; return f.record("restore") }
func (f *poolHarness) Observe(context.Context) ([]Observation, error) {
	if !f.closed {
		f.t.Fatal("gate open")
	}
	f.observations++
	rows := []Observation{{Name: "a"}, {Name: "b"}}
	for i := range rows {
		rows[i].Stopped = f.stopped
		rows[i].Ready = !f.stopped
		rows[i].Target = f.target
	}
	if f.change != nil {
		rows = f.change(f.observations, rows)
	}
	return rows, f.record("observe")
}
func (f *poolHarness) Eval(_ context.Context, e Endpoint, script []byte, env map[string]string) error {
	if env["HA_EXPECT_TENANT_ID"] != f.plan.TenantID || env["POSTGRES_HOST"] != e.Host || env["POSTGRES_PORT"] != strconv.Itoa(e.Port) {
		f.t.Fatal("unbound evaluation")
	}
	name := "verify:" + e.Host
	switch {
	case bytes.Equal(script, MoveScript()):
		if !f.closed || !f.stopped || e != f.plan.To || env["HA_POOL_DRAINED"] != "yes" || env["HA_PREVIOUS_HOST"] != f.plan.From.Host || env["HA_PREVIOUS_PORT"] != strconv.Itoa(f.plan.From.Port) {
			f.t.Fatal("unsafe move")
		}
		name = "move"
	case bytes.Equal(script, VerifyScript()):
		if len(env) != 3 {
			f.t.Fatal("unexpected maintenance flag on verification")
		}
	default:
		f.t.Fatal("unknown script")
	}
	if f.eval != nil {
		f.eval(e, script, env)
	}
	return f.record(name)
}

func TestMaintenanceOrderAndFailures(t *testing.T) {
	m := plannedMove()
	order := []string{"verify:127.0.0.1", "isolate", "observe", "stop", "observe", "move", "verify:localhost", "observe", "start", "observe", "verify:localhost", "observe", "restore"}
	for i, want := range []error{nil, ErrPreflight, ErrIsolation, ErrDrain, ErrStopped, ErrStopped, ErrMove, ErrVerify, ErrStopped, ErrReady, ErrReady, ErrVerify, ErrReady, ErrRestore} {
		f := &poolHarness{t: t, plan: m, fail: i}
		if got := m.Run(t.Context(), f); got != want {
			t.Fatalf("step %d: %v", i, got)
		}
		expected := order
		if i > 0 {
			expected = order[:i]
		}
		if want == ErrRestore {
			expected = append(slices.Clone(order), "isolate")
		}
		if !slices.Equal(expected, f.calls) || (i > 1 && !f.closed) {
			t.Fatalf("step %d: %v", i, f.calls)
		}
	}
}

func TestMaintenanceDrainAndResume(t *testing.T) {
	m := plannedMove()
	f := &poolHarness{t: t, plan: m, change: func(n int, r []Observation) []Observation {
		if n == 1 {
			r[1].Clients = 1
		}
		return r
	}}
	if err := m.run(t.Context(), f, false, time.Millisecond); err != nil || !slices.Equal(f.calls[2:5], []string{"observe", "observe", "stop"}) {
		t.Fatal(err, f.calls)
	}
	f = &poolHarness{t: t, plan: m, stopped: true, closed: true}
	if err := m.Resume(t.Context(), f); err != nil || slices.Contains(f.calls, "move") || f.calls[0] != "verify:localhost" || f.closed {
		t.Fatal(err, f.calls)
	}
}

func TestUnsafeObservationsKeepIngressClosed(t *testing.T) {
	m := plannedMove()
	for _, tc := range []struct {
		step   int
		change func([]Observation) []Observation
		want   error
	}{
		{1, func(r []Observation) []Observation { return r[:1] }, ErrDrain},
		{1, func(r []Observation) []Observation { r[1] = r[0]; return r }, ErrDrain},
		{1, func(r []Observation) []Observation { r[1].Name = "c"; return r }, ErrDrain},
		{1, func(r []Observation) []Observation { r[1].Clients = -1; return r }, ErrDrain},
		{2, func(r []Observation) []Observation { r[1].Stopped = false; return r }, ErrStopped},
		{2, func(r []Observation) []Observation { r[0].Clients = 1; return r }, ErrStopped},
		{3, func(r []Observation) []Observation { r[0].Ready = true; return r }, ErrStopped},
		{4, func(r []Observation) []Observation { r[1].Target = m.From; return r }, ErrReady},
		{5, func(r []Observation) []Observation { r[1].Ready = false; return r }, ErrReady},
	} {
		f := &poolHarness{t: t, plan: m, change: func(n int, r []Observation) []Observation {
			if n == tc.step {
				return tc.change(r)
			}
			return r
		}}
		if got := m.Run(t.Context(), f); got != tc.want || !f.closed || (tc.step <= 2 && slices.Contains(f.calls, "move")) {
			t.Fatal(got, f.calls)
		}
	}
}

func TestDrainCancellationAndInvalidMove(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := plannedMove()
	f := &poolHarness{t: t, plan: m, change: func(n int, r []Observation) []Observation { r[0].Clients = 1; cancel(); return r }}
	if err := m.Run(ctx, f); err != ErrDrain || !f.closed || slices.Contains(f.calls, "stop") {
		t.Fatal(err, f.calls)
	}
	m.Replicas = []string{"a", "a"}
	f.calls = nil
	if err := m.Run(t.Context(), f); err != ErrInvalidMove || len(f.calls) != 0 {
		t.Fatal(err)
	}
}

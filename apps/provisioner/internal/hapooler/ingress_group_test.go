package hapooler

import (
	"context"
	"testing"
	"time"
)

type multiRuntime struct {
	*gateRuntime
	loseAck     bool
	failAtReady *TCPIngress
}

func (r *multiRuntime) WithLease(ctx context.Context, fn func() error) error {
	if err := r.gateRuntime.WithLease(ctx, fn); err != nil {
		return err
	}
	if r.loseAck && r.target == plannedMove().To && !r.stopped {
		return ErrIngress
	}
	return nil
}
func (r *multiRuntime) Eval(context.Context, Endpoint, []byte, map[string]string) error { return nil }
func (r *multiRuntime) Observe(ctx context.Context) ([]Observation, error) {
	rows, err := r.gateRuntime.Observe(ctx)
	other := rows[0]
	other.Name = "b"
	if r.failAtReady != nil && r.target == plannedMove().To && !r.stopped {
		r.failAtReady.Close()
	}
	return append(rows, other), err
}

func TestIngressGroup(t *testing.T) {
	m := plannedMove()
	makeGate := func() *TCPIngress {
		return &TCPIngress{tenant: m.TenantID, clients: map[string]int{"a": 0}, cancel: func() {}}
	}
	a, b := makeGate(), makeGate()
	b.clients["b"] = 0
	if _, err := NewIngressGroup(a, a); err != ErrIngress {
		t.Fatal(err)
	}
	group, err := NewIngressGroup(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if a.Activate() != ErrIngress || group.Activate() != nil {
		t.Fatal("activation")
	}
	r := &multiRuntime{gateRuntime: &gateRuntime{target: m.From}}
	if a.Run(t.Context(), m, r) != ErrIsolation {
		t.Fatal("bypassed group")
	}
	wrong := m
	wrong.Replicas = []string{"a"}
	if group.Run(t.Context(), wrong, r) != ErrInvalidMove {
		t.Fatal("missing replica")
	}
	check := func(enabled bool) {
		t.Helper()
		for _, g := range group.members {
			if open, _, err := g.Status(); err != nil || open != enabled {
				t.Fatal(open, err)
			}
		}
	}
	check(true)
	a.clients["a"], b.clients["a"] = 2, 3
	c := gatedControl{r, group}
	if c.Isolate(t.Context()) != nil {
		t.Fatal("isolation")
	}
	if rows, err := c.Observe(t.Context()); err != nil || rows[0].Clients != 5 {
		t.Fatal(rows, err)
	}
	a.clients["a"] = 0
	if c.Restore(t.Context()) == nil {
		t.Fatal("opened while draining")
	}
	check(false)
	r.observed = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- group.Run(ctx, m, r) }()
	select {
	case <-r.observed:
	case <-time.After(3 * time.Second):
		t.Fatal("drain not reached")
	}
	if group.Resume(ctx, m, r) != ErrIsolation {
		t.Fatal("overlapping operation")
	}
	cancel()
	if err := <-done; err != ErrDrain || r.stopped {
		t.Fatal(err)
	}
	check(false)
	b.clients["a"] = 0
	r.denyRestore = true
	if err := group.Run(t.Context(), m, r); err != ErrRestore {
		t.Fatal(err)
	}
	check(false)
	r.loseAck = true
	if err := group.Resume(t.Context(), m, r); err != ErrIsolation {
		t.Fatal(err)
	}
	check(false)
	r.loseAck = false
	if err := group.Resume(t.Context(), m, r); err != nil {
		t.Fatal(err)
	}
	check(true)
	r.target = m.From
	r.failAtReady = b
	if err := group.Resume(t.Context(), m, r); err != ErrReady {
		t.Fatal(err)
	}
	if open, _, err := a.Status(); open || err != nil {
		t.Fatal(open, err)
	}
}

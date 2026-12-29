package hapooler

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

type gateRuntime struct {
	observed             chan struct{}
	stopped, denyRestore bool
	target               Endpoint
}

func (b *gateRuntime) WithLease(_ context.Context, fn func() error) error {
	if b.denyRestore && b.target == plannedMove().To && !b.stopped {
		b.denyRestore = false
		return ErrIngress
	}
	return fn()
}
func (b *gateRuntime) Observe(context.Context) ([]Observation, error) {
	select {
	case b.observed <- struct{}{}:
	default:
	}
	return []Observation{{Name: "a", Stopped: b.stopped, Ready: !b.stopped, Target: b.target}}, nil
}
func (b *gateRuntime) Stop(context.Context) error { b.stopped = true; return nil }
func (b *gateRuntime) Start(_ context.Context, e Endpoint) error {
	b.target = e
	b.stopped = false
	return nil
}
func (b *gateRuntime) Eval(_ context.Context, _ Endpoint, _ []byte, env map[string]string) error {
	if env["HA_POOL_DRAINED"] == "yes" {
		return ErrMove
	}
	return nil
}

func TestIngressDrainAndResume(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, struct{ io.Reader }{c}) }()
		}
	}()
	m := plannedMove()
	listen := netip.MustParseAddrPort("127.0.0.1:0")
	pool := Endpoint{"127.0.0.1", l.Addr().(*net.TCPAddr).Port}
	g, err := NewTCPIngress(m.TenantID, []TCPRoute{{"session", "a", listen, pool}, {"transaction", "a", listen, pool}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	dial := func(route string) net.Conn {
		t.Helper()
		addr, _ := g.Address(route)
		c, err := net.DialTimeout("tcp", addr.String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	probe := func(c net.Conn, want bool) {
		t.Helper()
		c.SetDeadline(time.Now().Add(2 * time.Second))
		_, err := c.Write([]byte("x"))
		var b [1]byte
		if err == nil {
			_, err = io.ReadFull(c, b[:])
		}
		if e, ok := err.(net.Error); ok && e.Timeout() {
			t.Fatal(err)
		}
		if (err == nil && b[0] == 'x') != want {
			t.Fatalf("echo want %v, got %q, %v", want, b, err)
		}
	}
	probe(dial("session"), false)
	if err := g.Activate(); err != nil {
		t.Fatal(err)
	}
	b := &gateRuntime{target: m.From, observed: make(chan struct{}, 1)}
	if err := g.Run(t.Context(), m, b); err != ErrInvalidMove {
		t.Fatal(err)
	}
	m.Replicas = []string{"a"}
	a, c := dial("session"), dial("transaction")
	probe(a, true)
	probe(c, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- g.Run(ctx, m, b) }()
	select {
	case <-b.observed:
	case <-time.After(3 * time.Second):
		t.Fatal("no drain")
	}
	if open, n, err := g.Status(); open || n["a"] != 2 || err != nil {
		t.Fatal(open, n, err)
	}
	if err := g.Resume(ctx, m, b); err != ErrIsolation {
		t.Fatal(err)
	}
	if err := g.Activate(); err != ErrIngress {
		t.Fatal(err)
	}
	probe(dial("transaction"), false)
	probe(a, true)
	probe(c, true)
	cancel()
	if err := <-done; err != ErrDrain || b.stopped {
		t.Fatal(err, b.stopped)
	}
	probe(dial("session"), false)
	a.Close()
	c.Close()
	retry, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if err := g.Run(retry, m, b); err != ErrMove || !b.stopped {
		t.Fatal(err, b.stopped)
	}
	b.denyRestore = true
	if err := g.Resume(retry, m, b); err != ErrRestore {
		t.Fatal(err)
	}
	probe(dial("transaction"), false)
	if err := g.Resume(retry, m, b); err != nil {
		t.Fatal(err)
	}
	probe(dial("session"), true)
	probe(dial("transaction"), true)
	g.Close()
	if _, _, err := g.Status(); err != ErrIngress {
		t.Fatal(err)
	}
}

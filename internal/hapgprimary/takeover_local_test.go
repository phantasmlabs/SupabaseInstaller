package hapgprimary

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestLocalTakeoverWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := election(t)
	prev := f.policy.Previous
	old := &WriterGate{previous: prev, seen: prev, localSeat: "A", expires: time.Now().Add(time.Minute), observe: func(context.Context) (LeaderObservation, error) {
		return LeaderObservation{term: prev, started: time.Now(), strict: true}, nil
	}}
	listener := writerListener(t)
	addr := listener.Addr().(*net.TCPAddr)
	connect := func(g *WriterGate, seat string) (net.Conn, func()) {
		t.Helper()
		g.refresh(ctx)
		if err := g.Ready(); err != nil {
			t.Fatal(err)
		}
		db := writerListener(t)
		serving, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		target := WriterTarget{prev.Scope, prev.SystemID, seat, db.Addr().(*net.TCPAddr).AddrPort()}
		l := listener
		go func() { defer close(done); g.ServeWriter(serving, l, target, 1) }()
		t.Cleanup(stop)
		client, err := net.DialTimeout("tcp4", addr.String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { client.Close() })
		db.SetDeadline(time.Now().Add(2 * time.Second))
		backend, err := db.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { backend.Close() })
		backend.SetDeadline(time.Now().Add(2 * time.Second))
		client.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := backend.Write([]byte(seat)); err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if _, err := io.ReadFull(client, b[:]); err != nil || string(b[:]) != seat {
			t.Fatal(err)
		}
		return client, func() { stop(); <-done }
	}
	closed := func(c net.Conn) {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(time.Second))
		var b [1]byte
		_, err := c.Read(b[:])
		var ne net.Error
		if err == nil || errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("writer connection remained open")
		}
	}
	a, drain := connect(old, "A")
	probe := f.policy.Fence
	f.policy.Fence = func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		if q.Current == (LeaderTerm{}) {
			drain()
			closed(a)
		}
		return probe(ctx, q)
	}
	live := f.leader()
	live.term.Revision++
	c := LocalFailover{WithOwnership: func(_ context.Context, fn func() error) error { return fn() }, Alert: func(e error) { t.Fatal(e) }, ClaimAndPromote: func(context.Context, PromotionClaim) error { return nil }}
	h, err := c.watch(ctx, f.policy, func(context.Context) (bool, error) { return true, nil }, func(context.Context, PromotionClaim) (int64, error) { return 110, nil }, func(context.Context, string) (LeaderObservation, error) { live.started = time.Now(); return live, nil }, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	observe := func(context.Context) (LeaderObservation, error) { live.started = time.Now(); return live, nil }
	makeGate := func(rev int64) (*WriterGate, error) {
		return promotedGate(h, rev, true, time.Now().Add(time.Minute), f.policy.Witness, probe, observe)
	}
	if _, err := makeGate(prev.Revision); err == nil {
		t.Fatal("accepted stale deletion")
	}
	g, err := makeGate(f.before.DeletedAt)
	if err != nil {
		t.Fatal(err)
	}
	listener, err = net.ListenTCP("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	b, stop := connect(g, "B")
	defer stop()
	g.refresh(ctx)
	if err := g.Ready(); err != nil {
		t.Fatal(err)
	}
	last := f.signed[len(f.signed)-1]
	if last.DeletedAt != f.before.DeletedAt || last.Current != h.Current || last.Nonce == f.signed[len(f.signed)-2].Nonce {
		t.Fatal("stale challenge")
	}
	f.flush++
	g.refresh(ctx)
	if g.Ready() == nil {
		t.Fatal("changed WAL accepted")
	}
	closed(b)
	f.flush--
	live.term = prev
	g.refresh(ctx)
	if !g.invalid || g.Ready() == nil {
		t.Fatal("old term admitted")
	}
}

func TestLocalTakeoverPlanChecksSeatsBeforeLock(t *testing.T) {
	_, q, _, prev, _, _, _ := rewindFixture(t)
	prev.Seat = "A"
	plan := LocalTakeoverPlan{DCS: EtcdVacancyObserver{Previous: prev, Member: "dcs-a", Roots: x509.NewCertPool(), Client: tls.Certificate{Certificate: [][]byte{{1}}}}, Alert: func(error) { t.Fatal("unexpected alert") }}
	q.Leader, q.Target = "A", "A"
	for i, seat := range []string{"A", "B", "C"} {
		req := q
		req.DCS = standbyRequest(t, seat).DCS
		if i == 0 {
			req.Action, req.StandbyID = "ready", ""
		}
		plan.Requests[i] = req
	}
	locks := 0
	busy := errors.New("maintenance")
	plan.WithOwnership = func(context.Context, func() error) error { locks++; return busy }
	key := election(t).private
	if _, err := plan.Run(t.Context(), key); err != busy || locks != 1 {
		t.Fatal(err, locks)
	}
	plan.Requests[2] = plan.Requests[1]
	if _, err := plan.Run(t.Context(), key); err != ErrCandidate || locks != 1 {
		t.Fatal(err, locks)
	}
}

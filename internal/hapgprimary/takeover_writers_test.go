package hapgprimary

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestTakeoverWriters(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	term := gateTerm()
	gate := &WriterGate{previous: term, seen: term, localSeat: term.Seat, expires: time.Now().Add(time.Minute), observe: func(context.Context) (LeaderObservation, error) {
		return LeaderObservation{term: term, started: time.Now()}, nil
	}}
	gate.refresh(ctx)
	if err := gate.Ready(); err != nil {
		t.Fatal(err)
	}
	db := writerListener(t)
	ls := localWriters{writerListener(t), writerListener(t)}
	target := WriterTarget{term.Scope, term.SystemID, term.Seat, db.Addr().(*net.TCPAddr).AddrPort()}
	alerts := make(chan error, 2)
	done := make(chan error, 1)
	go func() { done <- ls.serve(ctx, gate, func(e error) { alerts <- e }, target, 1) }()
	dial := func(i int) net.Conn {
		t.Helper()
		c, e := net.DialTimeout("tcp4", ls[i].Addr().String(), time.Second)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	open := func(i int) net.Conn {
		t.Helper()
		c := dial(i)
		db.SetDeadline(time.Now().Add(time.Second))
		peer, e := db.AcceptTCP()
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { peer.Close() })
		return c
	}
	closed := func(c net.Conn) {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(time.Second))
		var b [1]byte
		_, err := c.Read(b[:])
		var ne net.Error
		if err == nil || errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("expected closed connection")
		}
	}
	first := open(0)
	closed(dial(1))
	ls[0].Close()
	select {
	case e := <-alerts:
		if e != ErrWriterIngress {
			t.Fatal(e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	closed(first)
	second := open(1)
	gate.mu.Lock()
	gate.revoke(ErrLeadershipUnknown)
	gate.mu.Unlock()
	closed(second)
	closed(dial(1))
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatal(err)
	}
}

func TestBindTakeoverWriters(t *testing.T) {
	a, b := writerListener(t), writerListener(t)
	addr := func(l *net.TCPListener) netip.AddrPort { return l.Addr().(*net.TCPAddr).AddrPort() }
	plan := LocalTakeover{Listen: addr(a), Alternate: addr(b)}
	a.Close()
	if _, err := plan.bindWriters(); err == nil {
		t.Fatal("partial bind")
	}
	b.Close()
	ls, err := plan.bindWriters()
	if err != nil || len(ls) != 2 {
		t.Fatal(err)
	}
	for _, l := range ls {
		l.Close()
	}
	for _, bad := range []netip.AddrPort{plan.Listen, netip.MustParseAddrPort("0.0.0.0:6201"), netip.MustParseAddrPort("127.0.0.1:5432")} {
		plan.Alternate = bad
		if _, err := plan.bindWriters(); err == nil {
			t.Fatal(bad)
		}
	}
}

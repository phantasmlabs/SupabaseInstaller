package hapgprimary

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestStorageSharesWriterRevocation(t *testing.T) {
	term := gateTerm()
	gate := &WriterGate{localSeat: term.Seat, previous: term, expires: time.Now().Add(time.Minute), observe: func(context.Context) (LeaderObservation, error) {
		return LeaderObservation{term: term, started: time.Now()}, nil
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate.refresh(ctx)
	if e := gate.Ready(); e != nil {
		t.Fatal(e)
	}
	store, storage, denied, db, sql := writerListener(t), writerListener(t), writerListener(t), writerListener(t), writerListener(t)
	dest := func(l *net.TCPListener) WriterTarget {
		return WriterTarget{Scope: term.Scope, SystemID: term.SystemID, Seat: term.Seat, Address: l.Addr().(*net.TCPAddr).AddrPort()}
	}
	done := make(chan error, 4)
	blocked := writerListener(t)
	go func() { done <- gate.ServeWriter(ctx, blocked, dest(db), 1, netip.MustParseAddr("127.0.0.1")) }()
	go func() { done <- gate.ServePrivateRelay(ctx, denied, dest(store), 1, netip.MustParseAddr("10.0.0.1")) }()
	// The production parser requires private IPv4. Use the same relay with
	// the loopback peer pinned for this isolated socket test.
	go func() {
		done <- gate.serveBound(ctx, storage, dest(store), make(chan struct{}, 1), netip.MustParseAddr("127.0.0.1"))
	}()
	go func() { done <- gate.ServeWriter(ctx, sql, dest(db), 1) }()
	dial := func(l *net.TCPListener) net.Conn {
		c, e := net.DialTimeout("tcp4", l.Addr().String(), time.Second)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(3 * time.Second))
		return c
	}
	closed := func(c net.Conn) {
		t.Helper()
		var b [1]byte
		n, e := c.Read(b[:])
		var ne net.Error
		if n != 0 || e == nil || errors.As(e, &ne) && ne.Timeout() {
			t.Fatal("connection not revoked", e)
		}
	}
	closed(dial(denied))
	closed(dial(blocked))
	pair := func(l, backend *net.TCPListener) (net.Conn, net.Conn) {
		c := dial(l)
		backend.SetDeadline(time.Now().Add(2 * time.Second))
		b, e := backend.Accept()
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { b.Close() })
		b.SetDeadline(time.Now().Add(3 * time.Second))
		if _, e = io.WriteString(c, "signed"); e != nil {
			t.Fatal(e)
		}
		raw := make([]byte, 6)
		if _, e = io.ReadFull(b, raw); e != nil || string(raw) != "signed" {
			t.Fatal(e)
		}
		return c, b
	}
	s, b := pair(storage, store)
	closed(dial(storage))
	q, d := pair(sql, db)
	gate.mu.Lock()
	gate.revoke(ErrLeadershipUnknown)
	gate.mu.Unlock()
	for _, c := range []net.Conn{s, b, q, d, dial(storage), dial(sql)} {
		closed(c)
	}
	cancel()
	for range 4 {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("relay did not stop")
		}
	}
}

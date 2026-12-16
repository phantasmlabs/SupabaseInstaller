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

func writerListener(t *testing.T) *net.TCPListener {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func TestWriterIngress(t *testing.T) {
	previous := gateTerm()
	term := previous
	term.Seat = "B"
	term.Lease++
	term.Revision++
	term.Timeline++
	isolated := false
	gate := &WriterGate{previous: previous, localSeat: term.Seat, expires: time.Now().Add(time.Minute),
		observe: func(context.Context) (LeaderObservation, error) {
			return LeaderObservation{term: term, started: time.Now(), strict: true}, nil
		},
		proof: func(_ context.Context, a, b LeaderTerm) (HandoffEvidence, error) {
			return HandoffEvidence{Previous: a, Current: b, OldWriterIsolated: isolated, ReplayTimeline: a.Timeline, Synchronous: true, FlushLSN: 64, ReplayLSN: 64}, nil
		}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db := writerListener(t)
	ingress := writerListener(t)
	target := WriterTarget{Scope: term.Scope, SystemID: term.SystemID, Seat: term.Seat, Address: db.Addr().(*net.TCPAddr).AddrPort()}
	done := make(chan error, 1)
	go func() { done <- gate.ServeWriter(ctx, ingress, target, 1) }()
	dial := func() *net.TCPConn {
		t.Helper()
		c, err := net.DialTimeout("tcp4", ingress.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c.(*net.TCPConn)
	}
	expectClosed := func(c net.Conn) {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var buf [1]byte
		n, err := c.Read(buf[:])
		var ne net.Error
		if n != 0 || err == nil || errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("session still open: %d %v", n, err)
		}
	}
	connect := func() (*net.TCPConn, *net.TCPConn) {
		t.Helper()
		client := dial()
		db.SetDeadline(time.Now().Add(2 * time.Second))
		backend, err := db.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { backend.Close() })
		backend.SetDeadline(time.Now().Add(2 * time.Second))
		client.SetDeadline(time.Now().Add(2 * time.Second))
		return client, backend
	}
	exchange := func(src, dst net.Conn, data string) {
		t.Helper()
		if _, err := io.WriteString(src, data); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, len(data))
		if _, err := io.ReadFull(dst, b); err != nil || string(b) != data {
			t.Fatal(err)
		}
	}
	expectClosed(dial())
	gate.refresh(ctx)
	expectClosed(dial())
	isolated = true
	gate.refresh(ctx)
	client, backend := connect()
	exchange(client, backend, "\x00\x00\x00\x08\x04\xd2\x16\x2f")
	exchange(backend, client, "S")
	expectClosed(dial()) // hard admission limit, never queued for a later term
	gate.refresh(ctx)
	exchange(client, backend, "tls")
	isolated = false
	gate.refresh(ctx)
	expectClosed(client)
	expectClosed(backend)
	expectClosed(dial())
	isolated = true
	gate.refresh(ctx)
	client, backend = connect()
	exchange(client, backend, "request")
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	expectClosed(backend)
	exchange(backend, client, "final response")
	cancel()
	expectClosed(client)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown stalled")
	}
}

func TestWriterIngressPins(t *testing.T) {
	term := gateTerm()
	gate := &WriterGate{previous: term, localSeat: term.Seat}
	target := WriterTarget{Scope: term.Scope, SystemID: term.SystemID, Seat: term.Seat, Address: netip.MustParseAddrPort("127.0.0.1:5432")}
	for _, bad := range []string{"loop", "public", "unspecified", "wrong-seat", "scope", "system", "limit"} {
		t.Run(bad, func(t *testing.T) {
			l := writerListener(t)
			q, limit := target, 8
			switch bad {
			case "loop":
				q.Address = l.Addr().(*net.TCPAddr).AddrPort()
			case "public":
				q.Address = netip.MustParseAddrPort("192.0.2.1:5432")
			case "unspecified":
				q.Address = netip.MustParseAddrPort("0.0.0.0:5432")
			case "wrong-seat":
				q.Seat = "C"
			case "scope":
				q.Scope = "other"
			case "system":
				q.SystemID = "456"
			case "limit":
				limit = 0
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := gate.ServeWriter(ctx, l, q, limit); err != ErrWriterIngress {
				t.Fatal(err)
			}
		})
	}
}

package socialedge

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestPrivatePair(t *testing.T) {
	for _, p := range []string{"10.1.1.1", "10.1.1.1,10.1.1.1", "10.1.1.1,127.0.0.1", "10.1.1.1,example.test", "10.1.1.1,10.1.1.2,10.1.1.3"} {
		if _, err := AdminTransport("admin.example.test", p); err == nil {
			t.Fatal("invalid edge pair accepted")
		}
	}
	tr, err := AdminTransport("admin.example.test", "10.1.1.1,10.1.1.2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tr.DialTLSContext(t.Context(), "tcp", "wrong.example.test:443"); err == nil {
		t.Fatal("wrong origin accepted")
	}
	ips := [2]string{"10.1.1.1", "10.1.1.2"}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	calls := 0
	conn, err := connectEdge(t.Context(), ips, func(ctx context.Context, ip string) (net.Conn, error) {
		if ip != ips[calls] {
			t.Fatal("unexpected order")
		}
		calls++
		if calls == 1 {
			return nil, errors.New("offline")
		}
		return left, nil
	})
	if err != nil || conn != left || calls != 2 {
		t.Fatal("expected peer connection")
	}
}

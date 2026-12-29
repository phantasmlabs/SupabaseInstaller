package hapgprimary

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func TestWriterRequiresPinnedContainerNetwork(t *testing.T) {
	m := member{scope: "cluster", network: "network"}
	for i, raw := range []string{
		`{"cluster":{"NetworkID":"network","IPAddress":"172.20.0.5"}}`,
		`{"cluster":{"NetworkID":"new","IPAddress":"172.20.0.5"}}`,
		`{"cluster":{"NetworkID":"network","IPAddress":"172.20.0.6"}}`,
		`{"cluster":{"NetworkID":"network","IPAddress":"172.20.0.5"},"extra":{}}`,
	} {
		run := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
			if args[len(args)-1] != "exact-id" {
				t.Fatal(args)
			}
			return []byte(raw), nil
		}
		if m.matchesWriterIP(t.Context(), run, "exact-id", netip.MustParseAddr("172.20.0.5")) != (i == 0) {
			t.Fatal(raw)
		}
	}
}

func TestAgentGateRejectsReplacedLeaseOnFirstObservation(t *testing.T) {
	_, q, r, term, _, _, _ := rewindFixture(t)
	q.Action, q.Leader, q.Target = "ready", term.Seat, term.Seat
	g, err := r.NewAgentWriterGate(q, term, netip.MustParseAddr("172.20.0.5"), func(_ context.Context, fn func() error) error { return fn() })
	if err != nil {
		t.Fatal(err)
	}
	g.observe = func(context.Context) (LeaderObservation, error) { return LeaderObservation{}, ErrLeadershipUnknown }
	g.refresh(t.Context())
	if g.invalid || g.Ready() == nil {
		t.Fatal("temporary observation failure changed the term")
	}
	replaced := term
	replaced.Revision++
	replaced.Lease++
	replaced.Timeline++
	g.observe = func(context.Context) (LeaderObservation, error) {
		return LeaderObservation{term: replaced, started: time.Now(), strict: true}, nil
	}
	g.refresh(t.Context())
	if !g.invalid || g.Ready() == nil {
		t.Fatal("new lease was not terminal")
	}
}

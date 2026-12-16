package hapgprimary

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"supabase-manager/internal/contracts"
)

func gateTerm() LeaderTerm {
	return LeaderTerm{Scope: "scope", Seat: "A", SystemID: "123", Timeline: 2, Cluster: 8, Revision: 120, Lease: 32}
}

func TestWriterGatePinsLocalSeat(t *testing.T) {
	p := standbyRequest(t, "C")
	q := contracts.HASwitchRequest{ID: strings.Repeat("8", 32), Epoch: time.Now().UnixNano(), PrimaryID: p.PrimaryID, StandbyID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: p.DCS, Action: "ready", Leader: "C", Target: "C"}
	prev := gateTerm()
	prev.SystemID, prev.Scope = p.SystemID, p.DCS.Workspace.Scope
	r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("e", 64)}
	g, err := r.NewWriterGate(q, prev, nil)
	if err != nil || g.Ready() != ErrLeadershipUnknown {
		t.Fatal(err)
	}
	if _, err = r.NewWriterGate(q, gateTerm(), nil); err == nil {
		t.Fatal("unbound previous term")
	}
	q.Leader, q.Target = "B", "B"
	if _, err = r.NewWriterGate(q, prev, nil); err == nil {
		t.Fatal("wrong seat")
	}
}

func TestWriterGateFencing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prev := gateTerm()
		term := prev
		term.Seat = "B"
		term.Timeline++
		term.Revision++
		term.Lease++
		var isolated, replaced atomic.Bool
		g := &WriterGate{previous: prev, expires: time.Now().Add(time.Minute),
			observe: func(context.Context) (LeaderObservation, error) {
				current := term
				if replaced.Load() {
					current.Revision++
					current.Lease++
					current.Timeline++
				}
				return LeaderObservation{term: current, started: time.Now(), strict: true}, nil
			},
			proof: func(_ context.Context, a, b LeaderTerm) (HandoffEvidence, error) {
				return HandoffEvidence{Previous: a, Current: b, OldWriterIsolated: isolated.Load(), Synchronous: true, ReplayTimeline: a.Timeline, ReplayLSN: 48, FlushLSN: 48}, nil
			},
		}
		done := make(chan error, 1)
		go func() { done <- g.Run(t.Context()) }()
		synctest.Wait()
		if g.Ready() != ErrOldWriter {
			t.Fatal("admitted without fence")
		}
		isolated.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		seen, permit, err := g.Permit()
		if err != nil || seen != term {
			t.Fatal(seen, err)
		}
		if g.Run(t.Context()) == nil {
			t.Fatal("concurrent run")
		}
		time.Sleep(12 * time.Second)
		synctest.Wait()
		if g.Ready() != nil || permit.Err() != nil {
			t.Fatal("successful refresh dropped admission")
		}
		isolated.Store(false)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if permit.Err() == nil || g.Ready() != ErrOldWriter {
			t.Fatal("lost fence ignored")
		}
		isolated.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		_, next, err := g.Permit()
		if err != nil || next == permit || permit.Err() == nil {
			t.Fatal("reused cancelled permit")
		}
		replaced.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if next.Err() == nil || g.Ready() == nil || <-done != ErrLeadershipUnknown {
			t.Fatal("replacement accepted with old anchor")
		}
	})
}

func TestWriterGateExpiry(t *testing.T) {
	for _, tc := range []string{"timeout", "cancel", "certificate", "error"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				term := gateTerm()
				count := 0
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				g := &WriterGate{previous: term, expires: time.Now().Add(time.Minute), observe: func(sample context.Context) (LeaderObservation, error) {
					count++
					if count == 1 {
						return LeaderObservation{term: term, started: time.Now()}, nil
					}
					if tc != "error" {
						<-sample.Done()
					}
					return LeaderObservation{}, ErrLeadershipUnknown
				}}
				if tc == "certificate" {
					g.expires = time.Now().Add(4 * time.Second)
				}
				go g.Run(ctx)
				synctest.Wait()
				_, permit, err := g.Permit()
				if err != nil {
					t.Fatal(err)
				}
				switch tc {
				case "cancel":
					cancel()
				case "error":
					time.Sleep(2 * time.Second)
				case "certificate":
					time.Sleep(4 * time.Second)
				case "timeout":
					time.Sleep(10 * time.Second)
				}
				synctest.Wait()
				if permit.Err() == nil || g.Ready() == nil {
					t.Fatal("stale permit")
				}
				cancel()
				synctest.Wait()
				if g.Run(ctx) != ErrLeadershipUnknown {
					t.Fatal("restarted gate")
				}
			})
		})
	}
}

func TestWriterGrantExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		term := gateTerm()
		g := &WriterGate{previous: term, expires: time.Now().Add(time.Hour), observe: func(context.Context) (LeaderObservation, error) {
			return LeaderObservation{term: term, started: time.Now()}, nil
		}}
		expiry := time.Now().Add(time.Second)
		if err := g.LimitPermit(func(context.Context, LeaderTerm) (time.Time, error) { return expiry, nil }); err != nil {
			t.Fatal(err)
		}
		g.refresh(t.Context())
		_, permit, err := g.Permit()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if permit.Err() == nil || g.Ready() == nil {
			t.Fatal("expired grant still writable")
		}
		g.refresh(t.Context())
		if g.Ready() == nil {
			t.Fatal("stale grant replayed")
		}
		expiry = time.Now().Add(5 * time.Second)
		g.refresh(t.Context())
		_, current, err := g.Permit()
		if err != nil || current == permit {
			t.Fatal("renewal did not create a fresh permit", err)
		}
		expiry = time.Now().Add(6 * time.Second)
		g.refresh(t.Context())
		if current.Err() != nil {
			t.Fatal("rolling grant dropped an active permit")
		}
	})
}

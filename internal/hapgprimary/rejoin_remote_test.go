package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"strings"
	"testing"
	"time"
)

func TestShadowProof(t *testing.T) {
	p, v, q, next := remoteReplicaFixture(t)
	p.TLS.ExpiresAt = time.Now().Add(time.Hour)
	proof, e := p.shadowProof(q, v.ReplayLSN, next)
	if e != nil || proof.Current != next || proof.Previous != v.Source {
		t.Fatal(e)
	}
	for _, flush := range []uint64{v.ReplayLSN - 1, v.ReplayLSN + 1} {
		if _, e := p.shadowProof(q, flush, next); e == nil {
			t.Fatal("accepted mismatched strict WAL")
		}
	}
	for _, mutate := range []func(*LeaderTerm){
		func(l *LeaderTerm) { l.Revision = q.ReadRevision },
		func(l *LeaderTerm) { l.Seat = "C" },
		func(l *LeaderTerm) { l.Timeline-- },
		func(l *LeaderTerm) { l.Cluster++ },
	} {
		l := next
		mutate(&l)
		if _, e := p.shadowProof(q, v.ReplayLSN, l); e == nil {
			t.Fatal("unbound successor", l)
		}
	}
}

func TestDetachShadow(t *testing.T) {
	_, v, _, next := remoteReplicaFixture(t)
	proof := HandoffEvidence{Previous: v.Source, Current: next, ReplayLSN: v.ReplayLSN}
	pin := CleanStandby{Volume: "shadow", Seat: v.Source.Seat, Leader: next}
	for _, mode := range []string{"ok", "cancel", "stop", "fence", "ownership", "identity", "offline", "behind"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := LocalRejoin{ContainerID: "test", pin: pin, StandbyStatus: StandbyStatus{Standby: pin, InRecovery: true, ReadOnly: true, Streaming: true, TLS: true, Flush: 500, Replay: 500}}
			switch mode {
			case "cancel":
				cancel()
			case "identity":
				c.Standby.Volume = "other"
			case "offline":
				c.Streaming = false
			case "behind":
				c.Replay--
			}
			stopped := false
			e := c.detachShadow(ctx, proof, func(_ context.Context, h HandoffEvidence) error {
				if !stopped || h != proof {
					t.Fatal("unbound proof")
				}
				if mode == "fence" {
					return ErrOldWriter
				}
				return nil
			}, func(_ context.Context, fn func() error) error {
				if mode == "ownership" {
					return nil
				}
				return fn()
			}, func(ctx context.Context) error {
				if ctx.Err() != nil {
					t.Fatal("cancelled cleanup")
				}
				stopped = true
				if mode == "stop" {
					return ErrCandidate
				}
				return nil
			})
			if !stopped || (e == nil) != (mode == "ok") || (mode == "stop") != (e == ErrRewindQuarantine) || (mode != "stop" && (c.ContainerID != "" || c.Streaming)) {
				t.Fatal(e)
			}
		})
	}
}

func TestStageRejoinRequiresFreshFence(t *testing.T) {
	p, v, q, next := remoteReplicaFixture(t)
	p.TLS.ExpiresAt = time.Now().Add(time.Hour)
	pub, key, _ := ed25519.GenerateKey(nil)
	p.Witness = pub
	pin := ReplicaPin{request: p.Request, previous: v.Source, replay: v.ReplayLSN, container: strings.Repeat("1", 64)}
	for _, mode := range []string{"changed WAL", "old proof"} {
		called := false
		p.Fence = func(_ context.Context, a IsolationChallenge) (uint64, []byte, error) {
			called = true
			if a.Previous != v.Source || a.Current != next || a.Candidate != v.Seat || a.DeletedAt != q.DeletedAt || a.Nonce == [32]byte{} {
				t.Fatal(a)
			}
			n := v.ReplayLSN
			if mode == "changed WAL" {
				n++
			} else {
				a.Current = LeaderTerm{}
			}
			return n, ed25519.Sign(key, a.SigningBytes(n)), nil
		}
		own := func(_ context.Context, fn func() error) error {
			if e := fn(); e != ErrOldWriter {
				t.Fatal(mode, e)
			}
			return ErrOldWriter
		}
		if c, e := p.stageRejoin(t.Context(), pin, own, q, v.ReplayLSN, next); !called || e != ErrRewindHandoff || c.Standby.Volume != "" {
			t.Fatal(mode, e)
		}
	}
}

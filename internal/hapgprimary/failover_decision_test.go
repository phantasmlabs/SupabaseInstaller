package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"supabase-manager/internal/haconfig"
)

const lastFlush uint64 = 1 << 26

type electionFixture struct {
	policy        FailoverPolicy
	before, after Vacancy
	signed        []IsolationChallenge
	private       ed25519.PrivateKey
	flush         uint64
}

func election(t *testing.T) *electionFixture {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	prev := LeaderTerm{Scope: "cluster", SystemID: "123", Seat: "A", Revision: 100, Cluster: 9, Lease: 18, Timeline: 7}
	b := ReplicaProgress{Seat: "B", Source: prev, ReplayTimeline: 7, ReplayLSN: lastFlush, Eligible: true, ReadOnlyRecovery: true, Synchronous: true}
	c := b
	c.Seat = "C"
	c.Synchronous = false
	c.ReplayLSN--
	v := Vacancy{Previous: prev, DeletedAt: 105, ReadRevision: 108, ElectionAllowed: true, Replicas: [2]ReplicaProgress{b, c}}
	f := &electionFixture{before: v, after: v, private: key, flush: lastFlush}
	f.after.ReadRevision++
	read := false
	f.policy = FailoverPolicy{Previous: prev, Replication: "strict_sync", Witness: pub,
		Observe: func(context.Context) (Vacancy, error) {
			if read {
				return f.after, nil
			}
			read = true
			return f.before, nil
		},
		Fence: func(_ context.Context, q IsolationChallenge) (uint64, []byte, error) {
			f.signed = append(f.signed, q)
			return f.flush, ed25519.Sign(f.private, q.SigningBytes(f.flush)), nil
		}}
	return f
}

func (f *electionFixture) leader() LeaderObservation {
	curr := f.policy.Previous
	curr.Seat = "B"
	curr.Lease++
	curr.Revision = 110
	curr.Timeline++
	return LeaderObservation{term: curr, started: time.Now(), strict: f.policy.Replication == "strict_sync"}
}

func TestFailoverDecision(t *testing.T) {
	f := election(t)
	d, err := f.policy.Decide(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Candidate()
	if err != nil || got != f.after.Replicas[0] || d.VacancyRevision() != 105 {
		t.Fatal("candidate", got, err)
	}
	o := f.leader()
	proof, err := d.Confirm(t.Context(), o)
	if err != nil || o.Ready(f.policy.Previous, &proof) != nil || proof.FlushLSN != lastFlush {
		t.Fatal("not confirmed", err)
	}
	if len(f.signed) != 2 || f.signed[0].Current != (LeaderTerm{}) || f.signed[1].Current != o.term || f.signed[0].Nonce == f.signed[1].Nonce {
		t.Fatal("proof not renewed")
	}
	for _, edit := range []func(*LeaderObservation){
		func(o *LeaderObservation) { o.term.Lease = f.policy.Previous.Lease },
		func(o *LeaderObservation) { o.term.Revision = f.after.ReadRevision },
		func(o *LeaderObservation) { o.term.Seat = "C" },
		func(o *LeaderObservation) { o.term.Timeline-- },
		func(o *LeaderObservation) { o.strict = false },
		func(o *LeaderObservation) { o.started = d.decided.Add(-1) },
	} {
		bad := o
		edit(&bad)
		if _, err := d.Confirm(t.Context(), bad); err == nil {
			t.Fatal("accepted different promotion", bad)
		}
	}
	f.flush++
	if _, err := d.Confirm(t.Context(), o); err != ErrOldWriter {
		t.Fatal("changed flush", err)
	}
	d.until = time.Now()
	if _, err := d.Candidate(); err == nil {
		t.Fatal("expired candidate")
	}
	if _, err := d.Confirm(t.Context(), o); err == nil {
		t.Fatal("expired decision")
	}
}

func TestFailoverRefusal(t *testing.T) {
	for name, edit := range map[string]func(*electionFixture){
		"no quorum":               func(f *electionFixture) { f.before.ElectionAllowed = false },
		"maintenance after fence": func(f *electionFixture) { f.after.ElectionAllowed = false },
		"unknown policy":          func(f *electionFixture) { f.policy.Replication = "" },
		"lease returned":          func(f *electionFixture) { f.after.DeletedAt++ },
		"stale history":           func(f *electionFixture) { f.after.ReadRevision -= 2 },
		"other cluster":           func(f *electionFixture) { f.after.Previous.Cluster++ },
		"missing fence":           func(f *electionFixture) { f.policy.Fence = nil },
		"different witness": func(f *electionFixture) {
			f.policy.Witness = ed25519.NewKeyFromSeed(make([]byte, 32)).Public().(ed25519.PublicKey)
		},
		"wrong signed seat": func(f *electionFixture) {
			sign := f.policy.Fence
			f.policy.Fence = func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
				q.Candidate = "C"
				return sign(ctx, q)
			}
		},
		"missing flush":     func(f *electionFixture) { f.flush = 0 },
		"not synchronous":   func(f *electionFixture) { f.after.Replicas[0].Synchronous = false },
		"sync lag":          func(f *electionFixture) { f.flush++ },
		"replay regression": func(f *electionFixture) { f.policy.Replication = "async"; f.after.Replicas[0].ReplayLSN-- },
		"duplicate":         func(f *electionFixture) { f.before.Replicas[1].Seat = "B" },
		"wrong source":      func(f *electionFixture) { f.after.Replicas[0].Source.Lease++ },
		"wrong timeline":    func(f *electionFixture) { f.after.Replicas[0].ReplayTimeline++ },
		"two writers":       func(f *electionFixture) { f.after.Replicas[1].ReadOnlyRecovery = false },
		"candidate changed": func(f *electionFixture) { f.policy.Replication = "async"; f.after.Replicas[0].Eligible = false },
		"too far behind":    func(f *electionFixture) { f.policy.Replication = "async"; f.flush += haconfig.MaxFailoverLagBytes + 1 },
		"probe failed": func(f *electionFixture) {
			f.policy.Observe = func(context.Context) (Vacancy, error) { return f.before, errors.New("lost quorum") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := election(t)
			edit(f)
			d, err := f.policy.Decide(t.Context())
			if err == nil {
				t.Fatal("unexpected candidate")
			}
			if _, err := d.Candidate(); err == nil {
				t.Fatal("usable after failure")
			}
		})
	}
}

func TestFailoverLagAndReplay(t *testing.T) {
	f := election(t)
	f.policy.Replication = "async"
	f.flush += haconfig.MaxFailoverLagBytes
	f.before.Replicas[1].ReplayLSN = lastFlush
	f.after.Replicas[0], f.after.Replicas[1] = f.before.Replicas[1], f.before.Replicas[0]
	d, err := f.policy.Decide(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.Candidate(); err != nil || got.Seat != "B" {
		t.Fatal("unstable tie break", got, err)
	}
	if _, err := d.Confirm(t.Context(), f.leader()); err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(f.private, f.signed[0].SigningBytes(f.flush))
	f.policy.Fence = func(context.Context, IsolationChallenge) (uint64, []byte, error) { return f.flush, sig, nil }
	if _, err := f.policy.Decide(t.Context()); err != ErrOldWriter {
		t.Fatal("replayed fence", err)
	}
}

func TestFailoverCanceledDuringFence(t *testing.T) {
	f := election(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sign := f.policy.Fence
	f.policy.Fence = func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		cancel()
		return sign(ctx, q)
	}
	if _, err := f.policy.Decide(ctx); err == nil {
		t.Fatal("accepted canceled decision")
	}
}

package hapgprimary

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"supabase-manager/internal/haconfig"
)

func TestFailoverReasonDecision(t *testing.T) {
	for name, edit := range map[string]func(*electionFixture){
		"replica_identity": func(f *electionFixture) { f.before.Replicas[0].ReplayTimeline++ },
		"no_candidate":     func(f *electionFixture) { f.before.Replicas = [2]ReplicaProgress{} },
		"sync_unverified":  func(f *electionFixture) { f.before.Replicas[0].Synchronous = false },
		"candidate_changed": func(f *electionFixture) {
			f.after.Replicas[0].Synchronous = false
			f.after.Replicas[1].Synchronous = true
		},
		"replay_regressed": func(f *electionFixture) { f.after.Replicas[0].ReplayLSN-- },
		"replay_ahead":     func(f *electionFixture) { f.flush-- },
		"replay_lag":       func(f *electionFixture) { f.flush++ },
	} {
		t.Run(name, func(t *testing.T) {
			f := election(t)
			edit(f)
			_, e := f.policy.Decide(t.Context())
			if !errors.Is(e, ErrCandidate) || FailoverReason(fmt.Errorf("wrapped: %w", e)) != name {
				t.Fatalf("got %v, want %s", e, name)
			}
		})
	}
	f := election(t)
	f.policy.Replication = "async"
	f.flush += haconfig.MaxFailoverLagBytes + 1
	if _, e := f.policy.Decide(t.Context()); FailoverReason(e) != "replay_lag" {
		t.Fatal(e)
	}
}

func TestFailoverReasonRejectsExternalErrors(t *testing.T) {
	for _, e := range []error{errors.New("remote secret"), ErrReconcilePromotion, failoverFailure{"replica_sample", ErrLeadershipUnknown}} {
		f := election(t)
		f.policy.Observe = func(context.Context) (Vacancy, error) { return Vacancy{}, e }
		_, err := f.policy.Decide(t.Context())
		want := "dcs_unverified"
		if _, ok := e.(failoverFailure); ok {
			want = "replica_sample"
		}
		if !errors.Is(err, ErrLeadershipUnknown) || errors.Is(err, ErrReconcilePromotion) || FailoverReason(err) != want {
			t.Fatal(err)
		}
	}
	if FailoverReason(errors.New("arbitrary")) != "unknown" {
		t.Fatal("untrusted reason")
	}
}

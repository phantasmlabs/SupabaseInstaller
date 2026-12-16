package hapgprimary

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestLocalPatroniGrant(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := (LocalFailover{}).RunPatroni(ctx); err == nil {
		t.Fatal("unarmed election")
	}
	if _, err := (LocalFailover{}).AuthorizePatroni(ctx); err == nil {
		t.Fatal("missing authorization")
	}
	p := ReplicaPin{previous: election(t).policy.Previous, container: strings.Repeat("a", 64), boot: 76, replay: lastFlush}
	p.previous.Scope = "sbi-ha-" + strings.Repeat("d", 32)
	p.request.DCS.Workspace.Seat = "B"
	p.request.DCS.Workspace.Replication = "strict_sync"
	claim := PromotionClaim{Candidate: p.progress(), DeletedAt: 105, ReadRevision: 110}
	claim.Candidate.Eligible = true
	claim.Candidate.Synchronous = true
	calls := 0
	run := func(_ context.Context, in []byte, args ...string) ([]byte, error) {
		calls++
		if in != nil || len(args) != 8 || args[2] != p.container || args[7] != "pg-b" || !strings.Contains(args[6], `"reserved":110`) || !strings.Contains(args[5], "pre_promote") {
			t.Fatal("wrong election target")
		}
		return []byte("promoted\n"), nil
	}
	if err := p.promoteLocked(ctx, claim, run); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*PromotionClaim){
		func(q *PromotionClaim) { q.Candidate.Synchronous = false },
		func(q *PromotionClaim) { q.Candidate.ReplayLSN++ },
		func(q *PromotionClaim) { q.Candidate.Seat = "C" },
		func(q *PromotionClaim) { q.ReadRevision = q.DeletedAt },
	} {
		q := claim
		change(&q)
		if p.promoteLocked(ctx, q, run) == nil {
			t.Fatal("invalid claim accepted")
		}
	}
	cancel()
	if p.promoteLocked(ctx, claim, run) == nil || calls != 1 {
		t.Fatal("unexpected execution")
	}
}

func TestLocalPatroniHook(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	if raw, err := exec.Command(python, "-I", "-B", "testdata/promotion_local.py").CombinedOutput(); err != nil {
		t.Fatal(err, string(raw))
	}
}

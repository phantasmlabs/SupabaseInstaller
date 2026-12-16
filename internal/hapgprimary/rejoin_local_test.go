package hapgprimary

import (
	"context"
	"testing"
)

func TestLocalRejoinRequiresLiveIsolation(t *testing.T) {
	_, q, r, _, _, proof, _ := rewindFixture(t)
	q.Leader, q.Target, q.Action = "B", "B", "ready"
	proof.Previous.Seat, proof.Current.Seat = "C", "B"
	calls := 0
	isolated := func(context.Context, HandoffEvidence) error { calls++; return ErrRewindHandoff }
	for _, test := range []string{"lost", "unconfirmed", "same", "stale", "missing"} {
		h := proof
		check := isolated
		switch test {
		case "unconfirmed":
			h.OldWriterIsolated = false
		case "same":
			h.Previous.Seat = "B"
		case "stale":
			h.Current.Timeline = h.Previous.Timeline
		case "missing":
			check = nil
		}
		c, err := r.RejoinLocal(t.Context(), q, h, check)
		if err != ErrRewindHandoff || c.ContainerID != "" || c.Standby.Volume != "" {
			t.Fatalf("%s accepted", test)
		}
	}
	if calls != 1 {
		t.Fatalf("expected only valid evidence to reach isolation check, got %d", calls)
	}
}
func TestLocalRejoinRejectsChangedBinding(t *testing.T) {
	c := LocalRejoin{node: member{owner: localRejoinOwner}}
	c.Standby.Volume = "changed"
	c.Streaming = true
	if c.Verify(t.Context(), func() bool { t.Fatal("checked changed identity"); return true }) == nil || c.Streaming || c.Stop(t.Context()) != ErrRewindQuarantine {
		t.Fatal("unbound handle accepted")
	}
}

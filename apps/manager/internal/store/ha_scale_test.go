package store

import (
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func checkScaleReservations(t *testing.T, s *Store, a, c contracts.HAGateway) {
	t.Helper()
	ctx, id := t.Context(), a.ServerID
	live := []contracts.HAGateway{a, c}
	start := ScaleCheckpoint{Primary: a.PrimaryID, Request: "{}", Held: "A", Current: [3]string{a.ID, "", c.ID}}
	empty := ScaleCheckpoint{}
	if err := s.CommitHAScale(ctx, id, empty, start, live, false); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.CommitHAScale(ctx, id, empty, start, live, false))
	d := start
	d.Drained = true
	requireHAConflict(t, s.CommitHAScale(ctx, id, start, d, live[:1], false))
	if got, err := s.HAScale(ctx, id); err != nil || got != start {
		t.Fatal(got, err)
	}
	if err := s.CommitHAScale(ctx, id, start, d, live, false); err != nil {
		t.Fatal(err)
	}
	stopping, err := s.HAGateway(ctx, a.ID)
	if err != nil || stopping.State != "stopping" {
		t.Fatal(err, stopping)
	}
	requireHAConflict(t, s.CommitHAScale(ctx, id, d, d, live[1:], true))
	stopped := stopping
	stopped.State, stopped.UpdatedAt = "stopped", time.Now().UTC()
	if err := s.UpdateHAGateway(ctx, stopping, stopped); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.CommitHAScale(ctx, id, d, d, live[1:], true); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CommitHAScale(ctx, id, d, empty, live[1:], false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HAScale(ctx, id); err != nil || got != empty {
		t.Fatal(got, err)
	}
}

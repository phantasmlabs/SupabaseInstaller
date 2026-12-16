package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"supabase-manager/internal/contracts"
)

func exampleStage(r contracts.HAReservation, n int) contracts.HAStage {
	now := time.Now().UTC()
	a := contracts.HAStage{ID: fmt.Sprintf("%032x", 1000+n), ReservationID: r.ID, State: "staging", CreatedAt: now, UpdatedAt: now, ExpiresAt: r.ExpiresAt}
	for i, seat := range r.Plan.Members {
		a.Members[i] = contracts.HAStageMember{Seat: string(rune('A' + i)), NodeID: seat.NodeID, State: "pending", SHA256: fmt.Sprintf("%064x", i+1)}
	}
	return a
}

func reserveForStage(t *testing.T, s *Store) contracts.HAReservation {
	t.Helper()
	enrollHASeats(t, s)
	r := exampleLease(0)
	if err := s.ReserveHA(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	return r
}

func moveStage(t *testing.T, s *Store, a contracts.HAStage, state, memberState string) contracts.HAStage {
	t.Helper()
	next := a
	next.State, next.UpdatedAt = state, time.Now().UTC()
	if memberState != "" {
		for i := range next.Members {
			next.Members[i].State = memberState
		}
	}
	if err := s.UpdateHAStage(t.Context(), a, next); err != nil {
		t.Fatalf("moving %s to %s (%s): %v", a.State, state, memberState, err)
	}
	return next
}

func TestHAStageLifecycle(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	r := reserveForStage(t, s)
	a := exampleStage(r, 1)
	if _, _, err := s.HAStage(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing attempt found")
	}
	r.Report.CheckedAt = time.Now().UTC()
	r.Report.Members[1].Resources.CPUPercent = 40
	if err := s.BeginHAStage(ctx, r, a); err != nil {
		t.Fatal(err)
	}
	saved, snapshot, err := s.HAStage(ctx, a.ID)
	if err != nil || saved != a || snapshot.ID != r.ID || snapshot.Report.Members[1].Resources.CPUPercent != 50 {
		t.Fatalf("lost original reservation or stage: %v", err)
	}
	requireHAConflict(t, s.ReleaseHAReservation(ctx, r.ID))
	second := exampleStage(r, 2)
	requireHAConflict(t, s.BeginHAStage(ctx, r, second))
	a = moveStage(t, s, a, "staging", "staged")
	a = moveStage(t, s, a, "staging", "verified")
	a = moveStage(t, s, a, "staged", "")
	requireHAConflict(t, s.ReleaseHAReservation(ctx, r.ID))
	a = moveStage(t, s, a, "discarding", "")
	requireHAConflict(t, s.ReleaseHAReservation(ctx, r.ID))
	requireHAConflict(t, s.BeginHAStage(ctx, r, second))
	a = moveStage(t, s, a, "discarded", "discarded")
	if rows, err := s.HAStages(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("discarded stage was active: %v %v", rows, err)
	}
	requireHAConflict(t, s.BeginHAStage(ctx, r, saved))
	requireHAConflict(t, s.UpdateHAStage(ctx, a, saved))
	if err := s.BeginHAStage(ctx, r, second); err != nil {
		t.Fatal(err)
	}
	second = moveStage(t, s, second, "discarding", "")
	moveStage(t, s, second, "discarded", "discarded")
	if err = s.ReleaseHAReservation(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if old, _, err := s.HAStage(ctx, a.ID); err != nil || old != a {
		t.Fatal("terminal attempt was lost")
	}
}

func TestHAStageRejectsInvalidBindingsAndTransitions(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	r := reserveForStage(t, s)
	a := exampleStage(r, 1)
	for _, edit := range []func(*contracts.HAStage){
		func(x *contracts.HAStage) { x.ID = "bad" },
		func(x *contracts.HAStage) { x.ReservationID = strings.Repeat("f", 32) },
		func(x *contracts.HAStage) { x.State = "discarding" },
		func(x *contracts.HAStage) { x.ExpiresAt = x.ExpiresAt.Add(time.Second) },
		func(x *contracts.HAStage) { x.CreatedAt = r.CreatedAt.Add(-time.Second) },
		func(x *contracts.HAStage) { x.UpdatedAt = x.CreatedAt.Add(-time.Second) },
		func(x *contracts.HAStage) { x.Members[1].NodeID = "node-c" },
		func(x *contracts.HAStage) { x.Members[1].Seat = "C" },
		func(x *contracts.HAStage) { x.Members[1].SHA256 = strings.Repeat("A", 64) },
		func(x *contracts.HAStage) { x.Members[1].State = "staged" },
	} {
		bad := a
		edit(&bad)
		requireHAConflict(t, s.BeginHAStage(ctx, r, bad))
	}
	bad := r
	bad.Report.CheckedAt = r.Report.CheckedAt.Add(-time.Minute)
	requireHAConflict(t, s.BeginHAStage(ctx, bad, a))
	bad = r
	bad.Plan.Replication = "strict_sync"
	requireHAConflict(t, s.BeginHAStage(ctx, bad, a))
	if err := s.BeginHAStage(ctx, r, a); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*contracts.HAStage){
		func(x *contracts.HAStage) { x.ID = strings.Repeat("f", 32) },
		func(x *contracts.HAStage) { x.ExpiresAt = x.ExpiresAt.Add(time.Second) },
		func(x *contracts.HAStage) { x.State = "staged" },
		func(x *contracts.HAStage) { x.Members[0].SHA256 = strings.Repeat("a", 64) },
		func(x *contracts.HAStage) { x.Members[0].State = "verified" },
		func(x *contracts.HAStage) { x.Members[0].State = "discarded" },
		func(x *contracts.HAStage) { x.State = "discarding"; x.Members[0].State = "staged" },
		func(x *contracts.HAStage) {
			x.State = "discarded"
			for i := range x.Members {
				x.Members[i].State = "discarded"
			}
		},
	} {
		next := a
		edit(&next)
		requireHAConflict(t, s.UpdateHAStage(ctx, a, next))
	}
	a = moveStage(t, s, a, "staging", "staged")
	wrong := a
	wrong.Members[1].State = "pending"
	requireHAConflict(t, s.UpdateHAStage(ctx, a, wrong))
	a = moveStage(t, s, a, "discarding", "")
	wrong = a
	wrong.State = "discarded"
	requireHAConflict(t, s.UpdateHAStage(ctx, a, wrong))
	wrong.State = "staging"
	requireHAConflict(t, s.UpdateHAStage(ctx, a, wrong))
}

func TestHAStageCASAcrossConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stages.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	r := reserveForStage(t, s)
	ctx := t.Context()
	race := func(run func(*Store, int) error) {
		t.Helper()
		start := make(chan struct{})
		results := make(chan error, 2)
		for i, store := range []*Store{s, other} {
			go func() { <-start; results <- run(store, i) }()
		}
		close(start)
		l, rr := <-results, <-results
		if !(l == nil && errors.Is(rr, ErrHAConflict) || rr == nil && errors.Is(l, ErrHAConflict)) {
			t.Fatalf("expected one winner, got %v / %v", l, rr)
		}
	}
	race(func(db *Store, i int) error { return db.BeginHAStage(ctx, r, exampleStage(r, i)) })
	all, err := s.HAStages(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("attempt count = %d: %v", len(all), err)
	}
	before := all[0]
	// Same timestamp and parent state: compare the full member snapshot.
	race(func(db *Store, i int) error {
		next := before
		next.Members[i].State = "staged"
		return db.UpdateHAStage(ctx, before, next)
	})
	current, _, err := other.HAStage(ctx, before.ID)
	if err != nil || (current.Members[0].State == "staged") == (current.Members[1].State == "staged") {
		t.Fatal("concurrent update overwrote member progress")
	}
}

func TestHAStageRechecksClaimsAtCommit(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"generation", "UPDATE managed_nodes SET generation=2 WHERE id='node-a'"},
		{"port", "DELETE FROM ha_reserved_ports WHERE node_id='node-c' AND port=8101"},
		{"capacity", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t)
			r := reserveForStage(t, s)
			// The old sample has 4 free CPU cores. Only 3 are free on the
			// new Begin sample, so an additional 2-core lease must fence us.
			r.Report.Members[1].Resources.CPUPercent = 62.5
			a := exampleStage(r, 1)
			if err := s.BeginHAStage(ctx, r, a); err != nil {
				t.Fatal(err)
			}
			a = moveStage(t, s, a, "staging", "staged")
			a = moveStage(t, s, a, "staging", "verified")
			if err := s.CheckHAReservation(ctx, r); err != nil {
				t.Fatal(err)
			}
			if tc.mutation == "" {
				if err := s.ReserveHA(ctx, exampleLease(10)); err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.DB().Exec(tc.mutation); err != nil {
				t.Fatal(err)
			}
			next := a
			next.State = "staged"
			requireHAConflict(t, s.UpdateHAStage(ctx, a, next))
			a = moveStage(t, s, a, "discarding", "")
			moveStage(t, s, a, "discarded", "discarded")
		})
	}
}

func TestHAStageExpiredRecoveryAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), "stages.db")
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		r := reserveForStage(t, s)
		a := exampleStage(r, 1)
		if err = s.BeginHAStage(ctx, r, a); err != nil {
			t.Fatal(err)
		}
		a = moveStage(t, s, a, "staging", "staged")
		a = moveStage(t, s, a, "staging", "verified")
		time.Sleep(contracts.HAPrepareTTL)
		next := a
		next.State = "staged"
		if err := s.UpdateHAStage(ctx, a, next); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired attempt finalized: %v", err)
		}
		if err := s.ReleaseHAReservation(ctx, r.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired release: %v", err)
		}
		for _, m := range r.Plan.Members {
			if err := s.RecordNodeCapabilities(ctx, m.NodeID, 1, time.Now().UTC(), 2); err != nil {
				t.Fatal(err)
			}
		}
		// Expiry frees the ports but cannot rebind a pending attempt's ID.
		replacement := exampleLease(0)
		requireHAConflict(t, s.ReserveHA(ctx, replacement))
		replacement.ID = strings.Repeat("a", 32)
		if err := s.ReserveHA(ctx, replacement); err != nil {
			t.Fatal(err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if rows, err := s.HAStages(ctx); err != nil || len(rows) != 1 || rows[0] != a {
			t.Fatalf("lost expired attempt: %v %v", rows, err)
		}
		saved, old, err := s.HAStage(ctx, a.ID)
		if err != nil || old.ID != r.ID || !old.ExpiresAt.Equal(r.ExpiresAt) || saved != a {
			t.Fatalf("lost cleanup snapshot: %v", err)
		}
		next = a
		next.State = "discarding"
		next.Members[0].State = "discarded"
		next.UpdatedAt = time.Now().UTC()
		if err := s.UpdateHAStage(ctx, a, next); err != nil {
			t.Fatal(err)
		}
		moveStage(t, s, next, "discarded", "discarded")
		if err := s.CheckHAReservation(ctx, replacement); err != nil {
			t.Fatal("cleanup affected new lease")
		}
	})
}

func TestHAStageUsesFreshAttemptSampleWithinLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := openTestStore(t)
		r := reserveForStage(t, s)
		refresh := func() {
			t.Helper()
			for _, m := range r.Plan.Members {
				if err := s.RecordNodeCapabilities(ctx, m.NodeID, 1, time.Now().UTC(), 2); err != nil {
					t.Fatal(err)
				}
			}
		}
		time.Sleep(time.Minute)
		refresh()
		a := exampleStage(r, 1)
		requireHAConflict(t, s.BeginHAStage(ctx, r, a))
		r.Report = exampleLease(0).Report
		if err := s.BeginHAStage(ctx, r, a); err != nil {
			t.Fatal(err)
		}
		a = moveStage(t, s, a, "staging", "staged")
		a = moveStage(t, s, a, "staging", "verified")
		a = moveStage(t, s, a, "staged", "")
		a = moveStage(t, s, a, "discarding", "")
		moveStage(t, s, a, "discarded", "discarded")

		// A fresh heartbeat does not extend the lifetime of a prior sample.
		a = exampleStage(r, 2)
		if err := s.BeginHAStage(ctx, r, a); err != nil {
			t.Fatal(err)
		}
		a = moveStage(t, s, a, "staging", "staged")
		a = moveStage(t, s, a, "staging", "verified")
		time.Sleep(haSampleLifetime)
		refresh()
		next := a
		next.State = "staged"
		requireHAConflict(t, s.UpdateHAStage(ctx, a, next))
		a = moveStage(t, s, a, "discarding", "")
		moveStage(t, s, a, "discarded", "discarded")
	})
}

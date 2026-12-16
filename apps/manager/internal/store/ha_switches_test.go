package store

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"supabase-manager/internal/contracts"
)

func TestSwitchCASAndStandbyInterlock(t *testing.T) {
	ctx := t.Context()
	s, p, b, c := startingStandbys(t)
	ids := [2]string{b.ID, c.ID}
	var zero contracts.HASwitch
	now := time.Now().UTC()
	h := contracts.HASwitch{ID: fmt.Sprintf("%032x", 22010), PrimaryID: p.ID, ServerID: p.ServerID, SystemID: p.SystemID, Leader: "A", Target: "C", State: "switching", CreatedAt: now, UpdatedAt: now}
	requireHAConflict(t, s.ClaimHASwitch(ctx, zero, h, ids))
	for _, v := range []*contracts.HAStandby{&b, &c} {
		next := *v
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if err := s.UpdateHAStandby(ctx, *v, next); err != nil {
			t.Fatal(err)
		}
		*v = next
	}
	now = time.Now().UTC()
	h.CreatedAt, h.UpdatedAt = now, now
	requireHAConflict(t, s.ClaimHASwitch(ctx, zero, h, [2]string{c.ID, b.ID}))
	if err := s.ClaimHASwitch(ctx, zero, h, ids); err != nil {
		t.Fatal(err)
	}
	check := func(expected contracts.HASwitch) {
		t.Helper()
		rows, err := s.HASwitches(ctx)
		if err != nil || len(rows) != 1 || rows[0] != expected {
			t.Fatal(rows, err)
		}
		for _, v := range []contracts.HAStandby{b, c} {
			stop := v
			stop.State, stop.UpdatedAt = "stopping", time.Now().UTC()
			requireHAConflict(t, s.UpdateHAStandby(ctx, v, stop))
		}
	}
	check(h)
	other := h
	other.ID = fmt.Sprintf("%032x", 22011)
	requireHAConflict(t, s.ClaimHASwitch(ctx, zero, other, ids))
	retry := h
	retry.UpdatedAt = time.Now().UTC()
	requireHAConflict(t, s.ClaimHASwitch(ctx, h, retry, ids))
	if err := s.FinishHASwitch(ctx, h, h); err != nil {
		t.Fatal(err)
	}
	check(h)
	requireHAConflict(t, s.ClaimHASwitch(ctx, h, h, ids))
	if err := s.ClaimHASwitch(ctx, h, retry, ids); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.FinishHASwitch(ctx, h, h))
	active := retry
	active.Leader, active.State, active.UpdatedAt = "C", "active", time.Now().UTC()
	if err := s.FinishHASwitch(ctx, retry, active); err != nil {
		t.Fatal(err)
	}
	check(active)
	back := active
	back.State, back.Target, back.UpdatedAt = "switching", "A", time.Now().UTC()
	if err := s.ClaimHASwitch(ctx, active, back, ids); err != nil {
		t.Fatal(err)
	}
	check(back)
	closed := back
	closed.State, closed.Leader, closed.UpdatedAt = "closed", "A", time.Now().UTC()
	if err := s.FinishHASwitch(ctx, back, closed); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.HASwitches(ctx); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	requireHAConflict(t, s.ClaimHASwitch(ctx, zero, h, ids))
	stop := b
	stop.State, stop.UpdatedAt = "stopping", time.Now().UTC()
	if err := s.UpdateHAStandby(ctx, b, stop); err != nil {
		t.Fatal(err)
	}
}

func TestConfirmHASwitchCAS(t *testing.T) {
	ctx := t.Context()
	s, p, b, c := startingStandbys(t)
	for _, v := range []contracts.HAStandby{b, c} {
		next := v
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if err := s.UpdateHAStandby(ctx, v, next); err != nil {
			t.Fatal(err)
		}
	}
	ids := [2]string{b.ID, c.ID}
	now := time.Now().UTC()
	h := contracts.HASwitch{ID: fmt.Sprintf("%032x", 22010), PrimaryID: p.ID, ServerID: p.ServerID, SystemID: p.SystemID, Leader: "A", Target: "B", State: "switching", CreatedAt: now, UpdatedAt: now}
	if err := s.ClaimHASwitch(ctx, contracts.HASwitch{}, h, ids); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.PendingHASwitches(ctx); err != nil || len(rows) != 0 {
		t.Fatal("live claim selected", rows, err)
	}
	requireHAConflict(t, s.ConfirmHASwitch(ctx, h, ids))
	if err := s.FinishHASwitch(ctx, h, h); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.PendingHASwitches(ctx); err != nil || len(rows) != 1 || rows[0] != h {
		t.Fatal("released switch missing", rows, err)
	}
	requireHAConflict(t, s.ConfirmHASwitch(ctx, h, [2]string{c.ID, b.ID}))
	if err := s.ConfirmHASwitch(ctx, h, ids); err != nil {
		t.Fatal(err)
	}
	requireHAConflict(t, s.ConfirmHASwitch(ctx, h, ids))
	rows, err := s.HASwitches(ctx)
	if err != nil || len(rows) != 1 || rows[0].Leader != "B" || rows[0].State != "active" {
		t.Fatal(rows, err)
	}
}

func TestSwitchLeaseExpiredAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, p, b, c := startingStandbys(t)
		for _, v := range []contracts.HAStandby{b, c} {
			next := v
			next.State, next.UpdatedAt = "running", time.Now().UTC()
			if err := s.UpdateHAStandby(ctx, v, next); err != nil {
				t.Fatal(err)
			}
		}
		var seq int
		var name, path string
		if err := s.DB().QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		ids := [2]string{b.ID, c.ID}
		h := contracts.HASwitch{ID: fmt.Sprintf("%032x", 22010), PrimaryID: p.ID, ServerID: p.ServerID, SystemID: p.SystemID, Leader: "A", Target: "C", State: "switching", CreatedAt: now, UpdatedAt: now}
		if err := s.ClaimHASwitch(ctx, contracts.HASwitch{}, h, ids); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		time.Sleep(haSwitchLease)
		requireHAConflict(t, reopened.ConfirmHASwitch(ctx, h, ids))
		time.Sleep(time.Nanosecond)
		rows, err := reopened.PendingHASwitches(ctx)
		if err != nil || len(rows) != 1 || rows[0] != h {
			t.Fatal(rows, err)
		}
		if err := reopened.ConfirmHASwitch(ctx, h, ids); err != nil {
			t.Fatal(err)
		}
		requireHAConflict(t, reopened.FinishHASwitch(ctx, h, h))
	})
}

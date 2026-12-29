package hapreflight

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type switchFixture struct {
	expires time.Time
	primaryFixture
	operation    contracts.HASwitch
	standbys     []contracts.HAStandby
	leader, fail string
	writes       []string
	confirmed    int
	claimed      bool
}

func (f *switchFixture) HATrust(context.Context, string) (contracts.HATrust, error) {
	return contracts.HATrust{ServerID: "server", ExpiresAt: f.expires}, nil
}
func (f *switchFixture) HAPrimary(context.Context, string) (contracts.HAPrimary, error) {
	return f.p, nil
}
func (f *switchFixture) HAStandbys(context.Context) ([]contracts.HAStandby, error) {
	return f.standbys, nil
}
func (f *switchFixture) HASwitches(context.Context) ([]contracts.HASwitch, error) {
	if f.operation.State == "closed" {
		return nil, nil
	}
	return []contracts.HASwitch{f.operation}, nil
}
func (f *switchFixture) ClaimHASwitch(_ context.Context, before, next contracts.HASwitch, ids [2]string) error {
	if f.claimed || f.operation != before || ids != [2]string{"runB", "runC"} {
		return store.ErrHAConflict
	}
	f.claimed, f.operation = true, next
	return nil
}
func (f *switchFixture) FinishHASwitch(_ context.Context, before, next contracts.HASwitch) error {
	if !f.claimed || f.operation != before {
		return store.ErrHAConflict
	}
	f.claimed, f.operation = false, next
	return nil
}
func (f *switchFixture) ApplyHASwitch(_ context.Context, q contracts.HASwitchRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	seat := q.DCS.Workspace.Seat
	if q.DCS.Action != "check" || q.PrimaryID != f.p.ID || q.SystemID != f.p.SystemID || q.Epoch <= 0 || q.ID == "" || seat == "A" && q.StandbyID != "" || seat != "A" && q.StandbyID != "run"+seat {
		panic("invalid topology")
	}
	if q.Action == "confirmed" {
		f.confirmed++
		if q.ID != f.operation.ID || q.Epoch != f.operation.UpdatedAt.UnixNano() || q.Leader != f.leader || q.Target != f.leader || f.fail == "confirmed"+seat {
			return errors.New("unsealed or stale")
		}
		return nil
	}
	if q.Action == "inspect" || q.Action == "ready" {
		if f.leader != q.Leader || f.fail == q.Action+seat {
			return errors.New("not ready")
		}
		return nil
	}
	if !f.claimed || q.ID != f.operation.ID || q.Epoch != f.operation.UpdatedAt.UnixNano() {
		panic("mutation outside claim")
	}
	f.writes = append(f.writes, q.Action+seat)
	if f.fail == q.Action+seat {
		return errors.New("offline")
	}
	if q.Action == "switch" {
		if f.leader != seat {
			panic("wrong leader")
		}
		f.leader = q.Target
		return errors.New("lost reply")
	}
	return nil
}
func newSwitchFixture() (*switchFixture, Reservations) {
	f := &switchFixture{leader: "A", expires: time.Now().Add(time.Hour)}
	f.server.ID, f.server.State = "server", "prepared"
	f.saved.ID = "server"
	f.saved.Plan.Replication = "strict_sync"
	f.p = contracts.HAPrimary{ID: "primary", ServerID: "server", DCSID: "dcs", SystemID: "42", SeedID: "seed", State: "running"}
	f.d = contracts.HADCS{ID: "dcs", ServerID: "server", State: "running"}
	for i, seat := range []string{"A", "B", "C"} {
		f.server.Members[i].Seat = seat
		if i > 0 {
			f.standbys = append(f.standbys, contracts.HAStandby{ID: "run" + seat, Seat: seat, ServerID: "server", PrimaryID: "primary", SystemID: "42", SeedID: "seed", DCSID: "dcs", State: "running"})
		}
	}
	return f, Reservations{Store: f, Agent: f}
}

func TestSwitchRecoveryAndWriter(t *testing.T) {
	ctx := t.Context()
	f, s := newSwitchFixture()
	f.standbys[0].State = "starting"
	if _, err := s.Switch(ctx, "primary", "B"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal(err)
	}
	f.standbys[0].State = "running"
	f.fail = "disableA"
	if _, err := s.Switch(ctx, "primary", "B"); !errors.Is(err, ErrSwitchPending) || f.claimed || f.operation.State != "switching" || !slices.Equal(f.writes, []string{"enableB", "excludeC", "switchA", "disableA"}) {
		t.Fatal(err, f.writes, f.operation)
	}
	if _, err := s.Writer(ctx, "primary"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("advertised a pending writer")
	}
	if _, err := s.Switch(ctx, "primary", "A"); !errors.Is(err, ErrSwitchPending) {
		t.Fatal("unsafe cancellation after handoff")
	}
	if _, err := s.Switch(ctx, "primary", "C"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("retargeted pending switch")
	}
	f.writes = nil
	f.fail = ""
	op, err := s.Switch(ctx, "primary", "B")
	if err != nil || op.State != "active" || op.Leader != "B" || !slices.Equal(f.writes, []string{"disableA", "disableC", "enableB"}) {
		t.Fatal(err, f.writes, op)
	}
	if _, err := s.VerifyPrimary(ctx, "primary"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal("fixed role verification allowed")
	}
	if w, err := s.Writer(ctx, "primary"); err != nil || w.Host != "pg-b" || w.Port != 5432 || w.SystemID != "42" {
		t.Fatal(w, err)
	}
	f.fail = "readyC"
	if w, err := s.Writer(ctx, "primary"); !errors.Is(err, ErrSwitchChanged) || w.Host != "" {
		t.Fatal("stale writer", w, err)
	}
	f.fail = ""
	f.writes = nil
	closed, err := s.Switch(ctx, "primary", "A")
	if err != nil || closed.State != "closed" || closed.ID != op.ID || !slices.Equal(f.writes, []string{"enableA", "excludeC", "switchB", "disableB", "disableC", "enableA"}) {
		t.Fatal(err, f.writes, closed)
	}
}
func TestSwitchCancelBeforeHandoff(t *testing.T) {
	f, s := newSwitchFixture()
	f.fail = "excludeB"
	if _, err := s.Switch(t.Context(), "primary", "C"); !errors.Is(err, ErrSwitchPending) {
		t.Fatal(err)
	}
	f.fail = ""
	h, err := s.Switch(t.Context(), "primary", "A")
	if err != nil || h.State != "closed" || !slices.Equal(f.writes, []string{"enableC", "excludeB", "disableB", "disableC", "enableA"}) {
		t.Fatal(err, h, f.writes)
	}
}

func TestSwitchNearExpiryAllowsReturnOnly(t *testing.T) {
	f, s := newSwitchFixture()
	ctx := t.Context()
	f.expires = time.Now().Add(5 * time.Minute)
	if _, err := s.Switch(ctx, "primary", "C"); !errors.Is(err, store.ErrHAConflict) {
		t.Fatal(err)
	}
	f.expires = time.Now().Add(time.Hour)
	if _, err := s.Switch(ctx, "primary", "C"); err != nil {
		t.Fatal(err)
	}
	f.expires = time.Now().Add(5 * time.Minute)
	if _, err := s.VerifySwitch(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	if h, err := s.Switch(ctx, "primary", "A"); err != nil || h.State != "closed" {
		t.Fatal(err, h)
	}
}

func (f *switchFixture) PendingHASwitches(ctx context.Context) ([]contracts.HASwitch, error) {
	return f.HASwitches(ctx)
}
func (f *switchFixture) ConfirmHASwitch(_ context.Context, h contracts.HASwitch, ids [2]string) error {
	if f.operation != h || ids != [2]string{"runB", "runC"} || f.claimed {
		return store.ErrHAConflict
	}
	f.operation.Leader, f.operation.State = h.Target, "active"
	if h.Target == "A" {
		f.operation.State = "closed"
	}
	return nil
}

func TestRestartConfirmsOnlySealedSwitch(t *testing.T) {
	for _, target := range []string{"A", "C"} {
		f, s := newSwitchFixture()
		leader := "A"
		if target == "A" {
			leader = "C"
		}
		now := time.Now().Add(-time.Hour)
		f.operation = contracts.HASwitch{ID: "op", ServerID: f.p.ServerID, PrimaryID: f.p.ID, SystemID: f.p.SystemID, State: "switching", Leader: leader, Target: target, CreatedAt: now, UpdatedAt: now}
		before := f.operation
		for _, step := range []struct {
			live, failed string
			busy         bool
		}{{leader, "", false}, {target, "confirmedB", false}, {target, "", true}} {
			f.leader, f.fail, f.claimed = step.live, step.failed, step.busy
			if !errors.Is(s.ReconcileSwitches(t.Context()), ErrSwitchPending) || f.operation != before {
				t.Fatal("premature completion", step)
			}
		}
		f.claimed = false
		if err := s.ReconcileSwitches(t.Context()); err != nil || f.operation.Leader != target || f.operation.State == "switching" {
			t.Fatal(f.operation, err)
		}
		calls := f.confirmed
		if err := s.ReconcileSwitches(t.Context()); err != nil || f.confirmed != calls || calls != 12 || len(f.writes) != 0 {
			t.Fatal("operation replayed", err, f.writes, calls)
		}
	}
}

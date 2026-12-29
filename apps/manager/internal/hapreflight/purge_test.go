package hapreflight

import (
	"context"
	"errors"
	"strings"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"testing"
)

type purgeFixture struct {
	workspaceFixture
	p          store.HAPurge
	blockProbe bool
	attempts   [3]int
}

func (f *purgeFixture) HAWorkspace(context.Context, string) (contracts.HAWorkspace, error) {
	return f.op, nil
}
func (f *purgeFixture) HAPurgePlan(context.Context, store.HAShutdown) (store.HAPurge, error) {
	return f.p, nil
}
func (f *purgeFixture) PendingHAPurges(context.Context) ([]store.HAShutdown, error) {
	return []store.HAShutdown{f.p.HAShutdown}, nil
}
func (f *purgeFixture) BeginHAPurge(context.Context, store.HAPurge) error {
	f.p.Receipts = 0
	return nil
}
func (f *purgeFixture) AckHAPurge(_ context.Context, _ store.HAPurge, i int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.p.Receipts |= 1 << i
	return nil
}
func (f *purgeFixture) ApplyHAPurge(_ context.Context, r contracts.HAPurgeRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !r.Valid() {
		panic("invalid purge request")
	}
	if r.Action == "probe" {
		if f.blockProbe && r.Workspace.Seat == "C" {
			return errors.New("blocked")
		}
		return nil
	}
	i := r.Workspace.Seat[0] - 'A'
	f.attempts[i]++
	if i == 1 && f.attempts[i] == 1 {
		return errors.New("lost ack")
	}
	return nil
}
func TestPurgeChecksAllSeatsAndResumes(t *testing.T) {
	_, _, plan := fixture()
	f := &purgeFixture{blockProbe: true}
	id := strings.Repeat("1", 32)
	f.server = contracts.HAServer{ID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("d", 64)}
	for i, m := range plan.Members {
		f.server.Members[i] = contracts.HAServerMember{Seat: string(rune('A' + i)), Generation: m.Generation, NodeID: m.NodeID}
	}
	f.saved = contracts.HAAllocation{ID: id, State: "allocated", Plan: plan}
	w, e := newWorkspace(f.server, f.saved)
	if e != nil {
		t.Fatal(e)
	}
	w.State = "ready"
	f.op = w
	j := store.HAShutdown{Server: id, Run: strings.Repeat("2", 32), Hold: strings.Repeat("3", 32)}
	f.p = store.HAPurge{HAShutdown: j, Workspace: w.ID, Seed: strings.Repeat("4", 32), System: "123", Receipts: -1}
	s := Reservations{Store: f, Agent: f}
	for _, seat := range []string{"A", "B", "C"} {
		q, err := s.StoppedSeatPlan(t.Context(), j, seat)
		if err != nil || q.Action != "probe" || q.Workspace.Seat != seat || f.p.Receipts != -1 {
			t.Fatal("snapshot authorization", q, err)
		}
	}
	if s.PurgeData(t.Context(), j) != store.ErrHAConflict || f.attempts != [3]int{} || f.p.Receipts != -1 {
		t.Fatal("probe failure authorized deletion")
	}
	f.blockProbe = false
	if e := s.PurgeData(t.Context(), j); e != ErrPurgePending || f.p.Receipts != 5 || f.op.State != "ready" {
		t.Fatal(e, f.p, f.attempts)
	}
	if _, err := s.StoppedSeatPlan(t.Context(), j, "A"); err == nil {
		t.Fatal("snapshot during purge")
	}
	if e := (Reservations{Store: f, Agent: f}).ReconcilePurges(t.Context()); e != nil || f.op.State != "removed" || f.attempts != [3]int{1, 2, 1} {
		t.Fatal(e, f.op.State, f.attempts)
	}
}

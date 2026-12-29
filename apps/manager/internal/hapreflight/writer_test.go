package hapreflight

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type writerFixture struct {
	*switchFixture
	proxy                                    contracts.HAWriter
	actions                                  []string
	failStart, failStop, unsupported, change bool
}

func newWriterFixture() (*writerFixture, Reservations) {
	base, _ := newSwitchFixture()
	f := &writerFixture{switchFixture: base}
	f.leader = "C"
	now := time.Now().UTC()
	f.operation = contracts.HASwitch{ID: "handoff", ServerID: f.p.ServerID, PrimaryID: f.p.ID, SystemID: f.p.SystemID, Leader: "C", Target: "C", State: "active", CreatedAt: now, UpdatedAt: now}
	f.server.Members[0].Ports = map[string]int{"writer": 6543}
	f.server.Members[1].Ports = map[string]int{"writer": 6543}
	return f, Reservations{Agent: f, Store: f}
}

func (f *writerFixture) HAWriters(context.Context) ([]contracts.HAWriter, error) {
	if f.proxy.ID == "" || f.proxy.State == "stopped" {
		return nil, nil
	}
	return []contracts.HAWriter{f.proxy}, nil
}
func (f *writerFixture) HAWriter(_ context.Context, id string) (contracts.HAWriter, error) {
	if f.proxy.ID != id {
		return contracts.HAWriter{}, store.ErrNotFound
	}
	return f.proxy, nil
}
func (f *writerFixture) BeginHAWriter(_ context.Context, w contracts.HAWriter, ids [2]string) error {
	if ids != [2]string{"runB", "runC"} || w.State != "starting" || w.Port != 5432 || f.proxy.ID != "" {
		return store.ErrHAConflict
	}
	f.proxy = w
	return nil
}
func (f *writerFixture) UpdateHAWriter(_ context.Context, before, after contracts.HAWriter) error {
	if f.proxy != before {
		return store.ErrHAConflict
	}
	f.proxy = after
	return nil
}
func (f *writerFixture) ApplyHAWriter(_ context.Context, q contracts.HAWriterRequest) error {
	ws := q.DCS.Workspace
	if q.PrimaryID != f.p.ID || q.SystemID != f.p.SystemID || q.SeedID != f.p.SeedID || q.DCS.ID != f.p.DCSID || (ws.Seat == "A" && q.StandbyID != "") || (ws.Seat == "B" && q.StandbyID != "runB") || (q.Action != "probe" && (q.ID != f.proxy.ID || ws.Seat != f.proxy.Seat)) {
		panic("incorrect proxy deployment")
	}
	if q.Action != "stop" && (q.DCS.Action != "check" || q.Leader != f.leader) {
		panic("incorrect expected leader")
	}
	f.actions = append(f.actions, q.Action)
	switch q.Action {
	case "probe":
		if f.unsupported {
			return nodes.ErrHAWriterUnsupported
		}
	case "start":
		if f.proxy.State != "starting" {
			panic("unreserved proxy")
		}
		if f.failStart {
			return errors.New("lost reply")
		}
	case "check":
		if f.change {
			f.operation.State = "switching"
			f.operation.Target = "A"
		}
	case "stop":
		if q.DCS.Action != "stop" || q.Leader != "" || f.proxy.State != "stopping" {
			panic("unsafe cleanup")
		}
		if f.failStop {
			return errors.New("unreachable")
		}
	default:
		panic("invalid action")
	}
	return nil
}

func TestWriterTracksLiveLeadership(t *testing.T) {
	ctx := t.Context()
	for _, seat := range []string{"A", "B"} {
		f, s := newWriterFixture()
		got, created, err := s.StartWriter(ctx, f.server.ID, seat)
		if err != nil || !created || got.State != "running" || got.Seat != seat || !slices.Equal(f.actions, []string{"probe", "start", "check"}) {
			t.Fatal(got, err, f.actions)
		}
		f.leader, f.operation.Leader, f.operation.Target = "B", "B", "B"
		if next, created, err := s.StartWriter(ctx, f.server.ID, seat); err != nil || created || next != got || len(f.actions) != 4 || f.actions[3] != "check" {
			t.Fatal("restarted proxy", err)
		}
		f.change = true
		if _, err := s.VerifyWriter(ctx, got.ID); !errors.Is(err, ErrWriterChanged) {
			t.Fatal("missed concurrent handoff", err)
		}
		if _, err := s.VerifyWriter(ctx, got.ID); !errors.Is(err, ErrWriterChanged) || len(f.actions) != 5 {
			t.Fatal("verified while leadership unknown", err)
		}
		f.expires = time.Now().Add(-time.Hour)
		if err := s.StopWriter(ctx, got.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.StopWriter(ctx, got.ID); err != nil || len(f.actions) != 6 {
			t.Fatal("repeated shutdown", err)
		}
	}
}
func TestWriterPartialStartupCleanup(t *testing.T) {
	ctx := t.Context()
	f, s := newWriterFixture()
	f.failStart, f.failStop = true, true
	if _, _, err := s.StartWriter(ctx, f.server.ID, "A"); !errors.Is(err, ErrWriterCleanup) || f.proxy.State != "stopping" {
		t.Fatal("lost cleanup", err)
	}
	f.failStop = false
	if err := s.ReconcileWriters(ctx, time.Now()); err != nil || f.proxy.State != "stopped" {
		t.Fatal("cleanup not retried", err)
	}
	f.proxy.State = "starting"
	until := f.proxy.CreatedAt.Add(writerTimeout)
	if err := s.ReconcileWriters(ctx, until.Add(-1)); err != nil || f.proxy.State != "starting" {
		t.Fatal("premature cleanup", err)
	}
	if err := s.ReconcileWriters(ctx, until); err != nil || f.proxy.State != "stopped" {
		t.Fatal("not reconciled", err)
	}
}
func TestWriterRequiresReservedSeatAndReplicas(t *testing.T) {
	ctx := t.Context()
	f, s := newWriterFixture()
	conflict := func(seat string) {
		t.Helper()
		if _, _, err := s.StartWriter(ctx, f.server.ID, seat); !errors.Is(err, store.ErrHAConflict) || len(f.actions) != 0 {
			t.Fatal(err, f.actions)
		}
	}
	conflict("C")
	f.expires = time.Now().Add(9 * time.Minute)
	conflict("B")
	f.expires = time.Now().Add(time.Hour)
	f.standbys[1].State = "stopping"
	conflict("A")
	f.standbys[1].State = "running"
	f.unsupported = true
	if _, _, err := s.StartWriter(ctx, f.server.ID, "A"); !errors.Is(err, nodes.ErrHAWriterUnsupported) || f.proxy.ID != "" {
		t.Fatal("unsupported proxy reserved", err)
	}
}

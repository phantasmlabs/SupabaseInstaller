package hapreflight

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type rolloutFixture struct {
	rows            []store.RolloutSeat
	gates           []contracts.HAGateway
	log             []string
	fail, unhealthy string
}

func (f *rolloutFixture) read() ([]store.RolloutSeat, []contracts.HAGateway, error) {
	var live []contracts.HAGateway
	for _, g := range f.gates {
		if g.State == "running" {
			live = append(live, g)
		}
	}
	return f.rows, live, nil
}
func (f *rolloutFixture) VerifyGateway(_ context.Context, id string) (contracts.HAGateway, error) {
	for _, g := range f.gates {
		if g.ID == id && id != f.unhealthy {
			return g, nil
		}
	}
	return contracts.HAGateway{}, ErrGatewayChanged
}
func (f *rolloutFixture) DrainRolloutGate(_ context.Context, server, id, name, target string) error {
	for i, g := range f.gates {
		if id == g.ID && server == g.ServerID && name == f.rows[i].Name && target == f.rows[i].Target && f.rows[i].Step == "drain" {
			f.log = append(f.log, "drain "+g.Seat)
			f.gates[i].State = "stopped"
			f.rows[i].Step, f.rows[i].DrainedID = "restart-app", id
			return nil
		}
	}
	return store.ErrHAConflict
}
func (f *rolloutFixture) ResumeRolloutSeat(_ context.Context, server, id, name, target string) error {
	for i, g := range f.gates {
		if id == g.ID && server == g.ServerID && name == f.rows[i].Name && target == f.rows[i].Target && f.rows[i].DrainedID == id {
			f.log = append(f.log, "resume "+g.Seat)
			if f.fail == g.Seat {
				return ErrAppFailed
			}
			f.gates[i].ID, f.gates[i].State = "new-"+id, "running"
			f.rows[i].Step, f.rows[i].DrainedID = "verify", ""
			return nil
		}
	}
	return store.ErrHAConflict
}
func newRolloutFixture() (*rolloutFixture, RolloutBatch) {
	f := &rolloutFixture{}
	b := RolloutBatch{Name: "echo", Target: strings.Repeat("f", 64), Isolated: true}
	for i, seat := range []string{"A", "B", "C"} {
		id := strings.Repeat(string("abc"[i]), 32)
		b.Seats = append(b.Seats, RolloutMember{seat, id})
		f.rows = append(f.rows, store.RolloutSeat{Name: b.Name, Target: b.Target, Seat: seat, Step: "drain"})
		f.gates = append(f.gates, contracts.HAGateway{ID: id, ServerID: "server", PrimaryID: "primary", LocalOnly: true, Seat: seat, State: "running"})
	}
	return f, b
}
func TestRolloutBatchResume(t *testing.T) {
	f, b := newRolloutFixture()
	run := func() error { return runRolloutBatch(t.Context(), "server", b, f, f.read) }
	f.fail = "B"
	if !errors.Is(run(), ErrAppFailed) || !slices.Equal(f.log, []string{"drain A", "resume A", "drain B", "resume B"}) {
		t.Fatal(f.log)
	}
	f.fail = ""
	if !errors.Is(run(), store.ErrHAConflict) {
		t.Fatal("accepted stale approval")
	}
	b.Seats[0].Gateway = f.gates[0].ID
	f.log = nil
	if err := run(); err != nil || !slices.Equal(f.log, []string{"resume B", "drain C", "resume C"}) {
		t.Fatal(err, f.log)
	}
	for i := range b.Seats {
		b.Seats[i].Gateway = f.gates[i].ID
	}
	f.log = nil
	if err := run(); err != nil || len(f.log) != 0 {
		t.Fatal(err, f.log)
	}
}
func TestRolloutBatchGuards(t *testing.T) {
	for _, problem := range []string{"peer", "target", "extra", "switch", "missing", "shared", "after"} {
		t.Run(problem, func(t *testing.T) {
			f, b := newRolloutFixture()
			switch problem {
			case "peer":
				f.unhealthy = f.gates[2].ID
			case "target":
				f.rows[2].Target = "changed"
			case "extra":
				b.Seats = b.Seats[:2]
			case "switch":
				f.rows[1].Step = "switching"
			case "missing":
				f.gates[0].State = "stopped"
			case "shared":
				f.gates[0].LocalOnly = false
			case "after":
				f.unhealthy = "new-" + f.gates[0].ID
			}
			if err := runRolloutBatch(t.Context(), "server", b, f, f.read); err == nil {
				t.Fatal("unexpected success")
			}
			if problem == "after" {
				if !slices.Equal(f.log, []string{"drain A", "resume A"}) {
					t.Fatal(f.log)
				}
			} else if len(f.log) != 0 {
				t.Fatal(f.log)
			}
		})
	}
	_, b := newRolloutFixture()
	if !b.valid() {
		t.Fatal("valid batch rejected")
	}
	b.Isolated = false
	if b.valid() {
		t.Fatal("missing isolation")
	}
	b.Isolated = true
	b.Seats[1].Gateway = b.Seats[0].Gateway
	if b.valid() {
		t.Fatal("duplicate gateway")
	}
}

type mockEdge struct {
	held    string
	actions []string
}

func (e *mockEdge) Held() string { return e.held }
func (e *mockEdge) Hold(seat string) error {
	e.actions = append(e.actions, "hold "+seat)
	e.held = seat
	return nil
}
func (e *mockEdge) Release(seat string) error {
	e.actions = append(e.actions, "release "+seat)
	e.held = ""
	return nil
}

func TestManagedRollout(t *testing.T) {
	f, b := newRolloutFixture()
	b.Isolated, b.Managed = false, true
	for i, g := range f.gates {
		f.gates[i].Apps = []contracts.HAApp{{Seat: g.Seat, ServerID: g.ServerID, PrimaryID: g.PrimaryID, State: "running", Rest: 1, Functions: 1}}
	}
	services := []contracts.HAServicePlan{{Name: "gateway", MinimumReady: 2}, {Name: "postgrest", MinimumReady: 2}, {Name: "functions", MinimumReady: 2}}
	e := &mockEdge{}
	run := func() error { return walkRollout(t.Context(), "server", b, f, f.read, e, services) }
	for i := range services {
		services[i].MinimumReady = 3
		if !errors.Is(run(), ErrRolloutCapacity) || len(e.actions) > 0 || len(f.log) > 0 {
			t.Fatal("ignored capacity", services[i])
		}
		services[i].MinimumReady = 2
	}
	f.fail = "B"
	if !errors.Is(run(), ErrAppFailed) || e.held != "B" || !slices.Equal(e.actions, []string{"hold A", "release A", "hold B"}) {
		t.Fatal(e.actions)
	}
	b.Seats[0].Gateway = f.gates[0].ID
	f.fail = ""
	e.actions = nil
	if err := run(); err != nil || e.held != "" || !slices.Equal(e.actions, []string{"hold B", "release B", "hold C", "release C"}) {
		t.Fatal(err, e.actions)
	}
}

func TestDrainingOptionalServiceCapacity(t *testing.T) {
	services := []contracts.HAServicePlan{{Name: "gateway", MinimumReady: 1}, {Name: "postgrest", MinimumReady: 1}, {Name: "functions", MinimumReady: 1}, {Name: "storage", MinimumReady: 1}, {Name: "auth", MinimumReady: 1}, {Name: "supavisor", MinimumReady: 1}}
	live := map[string]contracts.HAGateway{}
	for _, seat := range []string{"A", "B"} {
		live[seat] = contracts.HAGateway{Seat: seat, Apps: []contracts.HAApp{{Seat: seat, State: "running", Rest: 1, Functions: 1, Auth: 1, Supavisor: 1, Storage: 1, StorageBackendSHA256: strings.Repeat("a", 64)}}}
	}
	if !enoughCapacity(live, "A", services) {
		t.Fatal("rejected healthy peer")
	}
	peer := &live["B"].Apps[0]
	peer.StorageBackendSHA256 = strings.Repeat("b", 64)
	if enoughCapacity(live, "A", services) {
		t.Fatal("different storage backend")
	}
	peer.StorageBackendSHA256 = strings.Repeat("a", 64)
	for _, n := range []*int{&peer.Auth, &peer.Supavisor, &peer.Storage} {
		*n = 0
		if enoughCapacity(live, "A", services) {
			t.Fatal("last service replica would be drained")
		}
		*n = 1
	}
}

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

type appFixture struct {
	*routeFixture
	app   contracts.HAApp
	calls []string
}

func (f *appFixture) HAApps(context.Context) ([]contracts.HAApp, error) {
	if f.app.ID == "" || f.app.State == "stopped" {
		return nil, nil
	}
	return []contracts.HAApp{f.app}, nil
}
func (f *appFixture) HAApp(context.Context, string) (contracts.HAApp, error) { return f.app, nil }
func (f *appFixture) UpdateHAApp(_ context.Context, before, after contracts.HAApp) error {
	if f.app != before {
		return store.ErrHAConflict
	}
	f.app = after
	return nil
}
func (f *appFixture) ApplyHAApp(_ context.Context, q contracts.HAAppRequest) error {
	if q.Action != "check" && q.Action != "stop" || q.ID != f.app.ID || q.Rest != 2 || q.Functions != 3 || q.Pool != 9 || q.Password != "" || q.JWTSecret != "" || q.StandbyID != "runC" || q.DCS.Action != q.Action || !slices.Equal(q.Hosts, []string{"writer-a", "writer-b"}) {
		panic("incorrect application request")
	}
	f.calls = append(f.calls, q.Action)
	if q.Action == "stop" && f.app.State != "stopping" {
		panic("unreserved cleanup")
	}
	if f.offline {
		return errors.New("agent unreachable")
	}
	return nil
}

func TestAppRoutesAndInterruptedStartup(t *testing.T) {
	ctx := t.Context()
	base, s := newWriterFixture()
	a, _, err := s.StartWriter(ctx, base.server.ID, "A")
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.ID, b.Seat = "proxy-b", "B"
	f := &appFixture{routeFixture: &routeFixture{writerFixture: base, rows: []contracts.HAWriter{a}}}
	s.Store, s.Agent = f, f
	f.server.Members[2].Replicas = map[string]int{"postgrest": 2, "functions": 3}
	f.saved.Plan.Services = []contracts.HAServicePlan{{Name: "postgrest", Pool: 9}}
	if _, _, err := s.StartApp(ctx, "server", "C"); !errors.Is(err, store.ErrHAConflict) || len(f.calls) > 0 {
		t.Fatal("accepted partial routes", err)
	}
	f.app = contracts.HAApp{ID: "app", Seat: "C", ServerID: "server", PrimaryID: a.PrimaryID, DCSID: a.DCSID, SeedID: a.SeedID, SystemID: a.SystemID, Rest: 2, Functions: 3, State: "running", CreatedAt: time.Now().UTC()}
	if _, err := s.VerifyApp(ctx, "app"); !errors.Is(err, ErrAppChanged) || len(f.calls) > 0 {
		t.Fatal("verified partial routes", err)
	}
	f.rows = []contracts.HAWriter{b, a}
	f.server.Members[2].Replicas = map[string]int{"postgrest": 4, "functions": 5}
	if _, _, err := s.StartSizedApp(ctx, "server", "C", 0, 3); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, _, err := s.StartSizedApp(ctx, "server", "C", 4, 3); !errors.Is(err, store.ErrHAConflict) || len(f.calls) > 0 {
		t.Fatal("changed running size", err)
	}
	if got, created, err := s.StartSizedApp(ctx, "server", "C", 2, 3); err != nil || created || got != f.app || !slices.Equal(f.calls, []string{"check"}) {
		t.Fatal(got, err)
	}
	f.calls = nil
	if got, created, err := s.StartApp(ctx, "server", "C"); err != nil || created || got != f.app || !slices.Equal(f.calls, []string{"check"}) {
		t.Fatal(got, err, f.calls)
	}
	if rows, err := s.AppRoutes(ctx, a.PrimaryID); err != nil || len(rows) != 1 || rows[0] != f.app {
		t.Fatal(rows, err)
	}
	f.calls = nil
	f.after = func() { f.app.State = "stopping" }
	if _, err := s.AppRoutes(ctx, a.PrimaryID); !errors.Is(err, ErrAppChanged) {
		t.Fatal("accepted changed application", err)
	}
	f.after = nil
	f.rows = nil
	f.expires = time.Now().Add(-time.Hour)
	f.operation.State = "switching"
	f.app.State = "starting"
	deadline := f.app.CreatedAt.Add(appTimeout)
	if err := s.ReconcileApps(ctx, deadline.Add(-1)); err != nil || len(f.calls) != 1 {
		t.Fatal("stopped live startup", err)
	}
	f.offline = true
	if err := s.ReconcileApps(ctx, deadline); !errors.Is(err, ErrAppCleanup) || f.app.State != "stopping" {
		t.Fatal("lost shutdown intent", err)
	}
	f.offline = false
	if err := s.ReconcileApps(ctx, deadline); err != nil || f.app.State != "stopped" || !slices.Equal(f.calls, []string{"check", "stop", "stop"}) {
		t.Fatal(err, f.calls)
	}
}

func (*appFixture) HAFunctionVersions(context.Context, string) ([]contracts.HAFunctionVersion, error) {
	return nil, nil
}

type logFixture struct {
	*appFixture
	offlineLogs bool
}

func (f *logFixture) HAApps(context.Context) ([]contracts.HAApp, error) {
	return []contracts.HAApp{f.app, {ServerID: "server", ID: "stopping", Seat: "A", State: "stopping"}, {ServerID: "other", Seat: "B"}}, nil
}
func (f *logFixture) AppLogs(_ context.Context, q contracts.HAAppRequest) (contracts.HAAppLogs, error) {
	if q.Action != "check" || q.Password != "" || f.offlineLogs {
		return contracts.HAAppLogs{}, ErrAppChanged
	}
	return contracts.HAAppLogs{Rest: contracts.HAAppLogCounts{Lines: 2}}, nil
}
func TestPartialAppLogs(t *testing.T) {
	base, s := newWriterFixture()
	a, _, err := s.StartWriter(t.Context(), base.server.ID, "A")
	if err != nil {
		t.Fatal(err)
	}
	f := &logFixture{appFixture: &appFixture{routeFixture: &routeFixture{writerFixture: base}}}
	s.Store, s.Agent = f, f
	f.server.Members[2].Replicas = map[string]int{"postgrest": 2, "functions": 3}
	f.app = contracts.HAApp{ID: "app", Seat: "C", ServerID: "server", PrimaryID: a.PrimaryID, DCSID: a.DCSID, SeedID: a.SeedID, SystemID: a.SystemID, Rest: 2, Functions: 3, State: "running"}
	for _, offline := range []bool{false, true} {
		f.offlineLogs = offline
		rows, err := s.ApplicationLogs(t.Context(), "server")
		if err != nil || len(rows) != 2 || rows[0].Seat != "A" || rows[0].Counts != nil || rows[1].Seat != "C" || (rows[1].Counts == nil) != offline {
			t.Fatal(rows, err)
		}
	}
}

func (*appFixture) HAAppReleases(context.Context, string) ([]contracts.HAFunctionRelease, error) {
	return nil, nil
}

type sizingProbe struct {
	*appFixture
	probes []contracts.HAAppRequest
}

func (f *sizingProbe) ApplyHAApp(_ context.Context, q contracts.HAAppRequest) error {
	f.probes = append(f.probes, q)
	return errors.New("stop after probe")
}

func TestAppSizedProbeWithinReservation(t *testing.T) {
	t.Setenv("HA_APP_SERVICES", "")
	ctx := t.Context()
	base, s := newWriterFixture()
	a, _, err := s.StartWriter(ctx, base.server.ID, "A")
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.ID, b.Seat = "proxy-b", "B"
	f := &sizingProbe{appFixture: &appFixture{routeFixture: &routeFixture{writerFixture: base, rows: []contracts.HAWriter{a, b}}}}
	s.Store, s.Agent = f, f
	f.server.Members[2].Replicas = map[string]int{"postgrest": 3, "functions": 4}
	f.saved.Plan.Services = []contracts.HAServicePlan{{Name: "postgrest", Pool: 9}}
	for _, pair := range [][2]int{{4, 1}, {2, 5}} {
		if _, _, err := s.StartSizedApp(ctx, "server", "C", pair[0], pair[1]); !errors.Is(err, store.ErrHAConflict) || len(f.probes) > 0 {
			t.Fatal("exceeded reservation", err)
		}
	}
	if _, _, err := s.StartSizedApp(ctx, "server", "C", 1, 2); !errors.Is(err, ErrAppFailed) || len(f.probes) != 1 {
		t.Fatal(err, len(f.probes))
	}
	q := f.probes[0]
	if q.Action != "probe" || q.Rest != 1 || q.Functions != 2 || q.Pool != 9 {
		t.Fatal("wrong replica or pool count")
	}
}

func TestFunctionLogEventsAcrossSeats(t *testing.T) {
	rows := []AppLogSeat{
		{Seat: "A", Counts: &contracts.HAAppLogs{Functions: contracts.HAAppLogCounts{Lines: 3}, Events: []string{"one", "two", "two"}}},
		{Seat: "B"},
		{Seat: "C", Counts: &contracts.HAAppLogs{Functions: contracts.HAAppLogCounts{Lines: 3}, Events: []string{"one", "three"}}},
	}
	deduplicateFunctionLogs(rows)
	if rows[0].Repeated != 1 || rows[2].Repeated != 1 || rows[2].Counts.Functions.Lines != 3 || rows[0].Counts.Events != nil || rows[2].Counts.Events != nil {
		t.Fatal(rows)
	}
}

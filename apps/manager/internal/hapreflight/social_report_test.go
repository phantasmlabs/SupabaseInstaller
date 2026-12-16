package hapreflight

import (
	"context"
	"errors"
	"testing"

	"supabase-manager/internal/contracts"
)

type testReportSeats map[string]bool

func (seats testReportSeats) HALoginReport(_ context.Context, q contracts.HALoginQuery) (contracts.LoginReport, error) {
	if !seats[q.PrimaryID] {
		return contracts.LoginReport{}, errors.New("not primary")
	}
	return contracts.LoginReport{Days: []contracts.LoginDay{{Day: "2026-12-15", Provider: "custom:wechat", Logins: 7, Users: 3}}}, nil
}
func TestReportRejectsAmbiguousWriter(t *testing.T) {
	queries := [3]contracts.HALoginQuery{{PrimaryID: "a"}, {PrimaryID: "b"}, {PrimaryID: "c"}}
	for _, seats := range []testReportSeats{{}, {"a": true}, {"b": true}, {"c": true}, {"a": true, "b": true}} {
		report, err := collectLoginReport(t.Context(), seats, queries)
		if len(seats) == 1 {
			if err != nil || len(report.Days) != 1 || report.Days[0].Logins != 7 {
				t.Fatal("lost or duplicated report", seats)
			}
		} else if err == nil || report.Valid() {
			t.Fatal("ambiguous writer accepted", seats)
		}
	}
}

type loginTopology struct {
	*switchFixture
	changed bool
}

func (f *loginTopology) HALoginReport(_ context.Context, q contracts.HALoginQuery) (contracts.LoginReport, error) {
	seat := q.DCS.Workspace.Seat
	if seat != f.leader || q.PrimaryID != "primary" || q.DCS.ID != "dcs" || q.DCS.Action != "check" || q.SeedID != "seed" || q.SystemID != "42" || q.StandbyID != map[string]string{"B": "runB", "C": "runC"}[seat] {
		return contracts.LoginReport{}, ErrPrimaryChanged
	}
	return contracts.LoginReport{Days: []contracts.LoginDay{}}, nil
}

func (f *loginTopology) HAPrimary(ctx context.Context, id string) (contracts.HAPrimary, error) {
	p, err := f.switchFixture.HAPrimary(ctx, id)
	if f.changed {
		p.SystemID = "43"
	}
	return p, err
}

func TestLoginReportFollowsPromotedSeat(t *testing.T) {
	base, s := newSwitchFixture()
	f := &loginTopology{switchFixture: base}
	s.Agent, s.Store = f, f
	for _, seat := range []string{"A", "B", "C"} {
		f.leader = seat
		if r, err := s.LoginReport(t.Context(), "server"); err != nil || !r.Valid() {
			t.Fatal(seat, err)
		}
	}
	if _, err := s.LoginReport(t.Context(), "other"); err == nil {
		t.Fatal("accepted unrelated server")
	}
	f.changed = true
	if _, err := s.LoginReport(t.Context(), "server"); err == nil {
		t.Fatal("accepted replaced cluster")
	}
}

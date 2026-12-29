package hapreflight

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

type GatewayRoute struct {
	ID       string `json:"id"`
	Seat     string `json:"seat"`
	Verified bool   `json:"verified"`
}
type GatewayReport struct {
	PrimaryID string         `json:"primaryId"`
	Routes    []GatewayRoute `json:"routes"`
	CheckedAt time.Time      `json:"checkedAt"`
}

// A failed individual probe must not obscure a successful sibling. Discard
// every result if the membership or leadership changed during observation.
func (s Reservations) GatewayRoutes(ctx context.Context, id string) (GatewayReport, error) {
	var zero GatewayReport
	snapshot := func() ([]contracts.HAGateway, error) {
		rows, err := s.Store.HAGateways(ctx)
		if err != nil {
			return nil, err
		}
		var out []contracts.HAGateway
		seen := map[string]bool{}
		for _, g := range rows {
			if g.PrimaryID != id {
				continue
			}
			if g.State != "running" || !g.PerSeat || seen[g.Seat] {
				return nil, ErrGatewayChanged
			}
			seen[g.Seat] = true
			out = append(out, g)
		}
		if len(out) < 2 || len(out) > 3 {
			return nil, ErrGatewayChanged
		}
		slices.SortFunc(out, func(a, b contracts.HAGateway) int { return strings.Compare(a.Seat, b.Seat) })
		return out, nil
	}
	rows, err := snapshot()
	if err != nil {
		return zero, err
	}
	before, err := s.currentSwitch(ctx, id)
	if err != nil || before.State == "switching" {
		return zero, ErrGatewayChanged
	}
	var apps []contracts.HAApp
	if !rows[0].LocalOnly {
		apps, err = s.AppRoutes(ctx, id)
		if err != nil {
			return zero, ErrGatewayChanged
		}
	}
	report := GatewayReport{PrimaryID: id}
	for _, g := range rows {
		if g.LocalOnly != rows[0].LocalOnly {
			return zero, ErrGatewayChanged
		}
		if g.LocalOnly {
			apps, err = s.appRoutes(ctx, id, g.Seat, false)
		}
		if err != nil || !slices.Equal(g.Apps, apps) {
			return zero, ErrGatewayChanged
		}
		req, err := s.gatewayRequest(ctx, g, "check")
		if err != nil {
			return zero, ErrGatewayChanged
		}
		ok := s.Agent.ApplyHAGateway(ctx, req) == nil
		report.Routes = append(report.Routes, GatewayRoute{ID: g.ID, Seat: g.Seat, Verified: ok})
	}
	current, err := snapshot()
	if err != nil || !reflect.DeepEqual(current, rows) {
		return zero, ErrGatewayChanged
	}
	if after, err := s.currentSwitch(ctx, id); err != nil || after != before || ctx.Err() != nil {
		return zero, ErrGatewayChanged
	}
	report.CheckedAt = time.Now().UTC()
	return report, nil
}

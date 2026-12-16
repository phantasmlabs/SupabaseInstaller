package hapreflight

import (
	"context"
	"slices"
	"strings"

	"supabase-manager/internal/contracts"
)

// AppRoutes returns only the currently managed seats. A seat transitioning
// during the observation invalidates the entire snapshot.
func (s Reservations) AppRoutes(ctx context.Context, id string) ([]contracts.HAApp, error) {
	return s.appRoutes(ctx, id, "", true)
}

// A local gateway pins exactly one app. Existing routes keep serving their
// captured release during a rollout. A new route must match the desired set.
func (s Reservations) appRoutes(ctx context.Context, id, seat string, requireDesired bool) ([]contracts.HAApp, error) {
	snapshot := func() ([]contracts.HAApp, error) {
		rows, err := s.Store.HAApps(ctx)
		if err != nil {
			return nil, err
		}
		var apps []contracts.HAApp
		for _, a := range rows {
			if a.PrimaryID != id || seat != "" && a.Seat != seat {
				continue
			}
			if a.State != "running" {
				return nil, ErrAppChanged
			}
			apps = append(apps, a)
		}
		if len(apps) == 0 || len(apps) > 3 {
			return nil, ErrAppChanged
		}
		slices.SortFunc(apps, func(a, b contracts.HAApp) int { return strings.Compare(a.Seat, b.Seat) })
		return apps, nil
	}
	apps, err := snapshot()
	if err != nil {
		return nil, err
	}
	before, err := s.currentSwitch(ctx, id)
	if err != nil || before.State == "switching" {
		return nil, ErrAppChanged
	}
	routes, err := s.WriterRoutes(ctx, id)
	if err != nil {
		return nil, ErrAppChanged
	}
	for _, a := range apps {
		req, _, err := s.appRequest(ctx, a, "check")
		desired, releaseErr := s.activeReleases(ctx, a.ServerID)
		if err != nil || releaseErr != nil || requireDesired && !sameReleases(desired, req.Releases) || !slices.Equal(routes.Hosts, req.Hosts) || s.Agent.ApplyHAApp(ctx, req) != nil {
			return nil, ErrAppChanged
		}
	}
	after, err := s.currentSwitch(ctx, id)
	if err != nil || before != after {
		return nil, ErrAppChanged
	}
	current, err := snapshot()
	if err != nil || !slices.Equal(current, apps) {
		return nil, ErrAppChanged
	}
	return apps, nil
}

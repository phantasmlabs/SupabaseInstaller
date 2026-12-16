package hapreflight

import (
	"context"
	"slices"

	"supabase-manager/internal/contracts"
)

// StartApps keeps confirmed seats on partial failure. StartApp rechecks those
// seats on retry. No gateway is created or modified by this operation.
func (s Reservations) StartApps(ctx context.Context, id, seats string) ([]contracts.HAApp, error) {
	if seats != "AB" && seats != "AC" && seats != "BC" && seats != "ABC" {
		return nil, ErrInvalid
	}
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return nil, err
	}
	rows, err := s.Store.HAApps(ctx)
	if err != nil {
		return nil, err
	}
	if err = checkBatchServices(server, rows); err != nil {
		return nil, err
	}
	releases, err := s.activeReleases(ctx, id)
	if err != nil {
		return nil, err
	}
	same := func() bool {
		current, err := s.activeReleases(ctx, id)
		return err == nil && sameReleases(current, releases)
	}
	start := func(ctx context.Context, server, seat string) (contracts.HAApp, bool, error) {
		return s.startPinnedApp(ctx, server, seat, &releases, "")
	}
	return runAppBatch(ctx, id, seats, len(releases) > 0, same, start, s.AppRoutes)
}

func sameReleases(current, releases []contracts.HAFunctionRelease) bool {
	return slices.EqualFunc(current, releases, func(a, b contracts.HAFunctionRelease) bool { return a.Name == b.Name && a.SHA256 == b.SHA256 })
}

func runAppBatch(ctx context.Context, id, seats string, jwt bool, same func() bool, start func(context.Context, string, string) (contracts.HAApp, bool, error), routes func(context.Context, string) ([]contracts.HAApp, error)) ([]contracts.HAApp, error) {
	apps := make([]contracts.HAApp, 0, len(seats))
	for _, seat := range seats {
		if ctx.Err() != nil || !same() {
			return nil, ErrAppChanged
		}
		a, _, err := start(ctx, id, string(seat))
		if err != nil {
			return nil, err
		}
		if a.ServerID != id || a.State != "running" || a.Seat != string(seat) || a.RequireJWT != jwt || a.PrimaryID == "" || len(apps) > 0 && a.PrimaryID != apps[0].PrimaryID {
			return nil, ErrAppChanged
		}
		apps = append(apps, a)
	}
	live, err := routes(ctx, apps[0].PrimaryID)
	if err != nil || !same() {
		return nil, ErrAppChanged
	}
	for _, a := range apps {
		if !slices.Contains(live, a) {
			return nil, ErrAppChanged
		}
	}
	return apps, nil
}

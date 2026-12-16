package hapreflight

import (
	"context"
	"slices"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

type ReleaseSeat struct {
	AppID    string                        `json:"appId"`
	Seat     string                        `json:"seat"`
	State    string                        `json:"state"`
	Releases []contracts.HAFunctionRelease `json:"releases"`
}

func (s Reservations) ReleaseSeats(ctx context.Context, id string) ([]ReleaseSeat, error) {
	rows, err := s.Store.HAApps(ctx)
	if err != nil {
		return nil, err
	}
	out := []ReleaseSeat{}
	for _, a := range rows {
		if a.ServerID != id {
			continue
		}
		releases, err := s.Store.HAAppReleases(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		cur, err := s.Store.HAApp(ctx, a.ID)
		if err != nil || cur != a {
			return nil, store.ErrHAConflict
		}
		if releases == nil {
			releases = []contracts.HAFunctionRelease{}
		}
		out = append(out, ReleaseSeat{a.ID, a.Seat, a.State, releases})
	}
	return out, nil
}

func (s Reservations) RollFunction(ctx context.Context, id, name, target, previous string) error {
	if !contracts.ValidHAFunctionName(name) || !nodeidentity.ValidFingerprint(target) || !nodeidentity.ValidFingerprint(previous) || target == previous {
		return ErrFunctionInvalid
	}
	src, err := s.functionSource(ctx, id, name, target)
	clear(src)
	if err != nil {
		return err
	}
	return s.Store.RollHAFunction(ctx, id, name, target, previous)
}

// ResumeRolloutSeat is explicitly requested after upstream isolation. It
// leaves completed steps intact so a retry can continue from a missing app
// or an already healthy replacement without restarting the latter.
func (s Reservations) ResumeRolloutSeat(ctx context.Context, server, id, name, target string) error {
	g, err := s.Store.HAGateway(ctx, id)
	if err != nil {
		return err
	}
	if g.ServerID != server || g.State != "stopped" || !g.LocalOnly || len(g.Apps) != 1 || g.Apps[0].Seat != g.Seat || g.Apps[0].Rest < 1 || g.Apps[0].Functions < 1 {
		return store.ErrHAConflict
	}
	releases, err := s.activeReleases(ctx, server)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(releases, func(r contracts.HAFunctionRelease) bool { return r.Name == name && r.SHA256 == target }) {
		return store.ErrHAConflict
	}
	for _, r := range releases {
		src, e := s.functionSource(ctx, server, r.Name, r.SHA256)
		clear(src)
		if e != nil {
			return e
		}
	}
	rows, err := s.Store.HAGateways(ctx)
	if err != nil {
		return err
	}
	for _, candidate := range rows {
		if candidate.PrimaryID != g.PrimaryID || !candidate.LocalOnly || candidate.Seat == g.Seat || candidate.State != "running" {
			continue
		}
		peer, e := s.VerifyGateway(ctx, candidate.ID)
		if e != nil {
			continue
		}
		stop, e := s.Store.ReserveRolloutRestart(ctx, g, peer, name, target)
		if e != nil {
			return e
		}
		if stop.ID != "" {
			if e = s.stopApp(ctx, stop); e != nil {
				return e
			}
		}
		app, _, e := s.startSizedApp(ctx, server, g.Seat, &releases, g.PrimaryID, g.Apps[0].Rest, g.Apps[0].Functions)
		if e != nil {
			return e
		}
		_, _, e = s.startGateway(ctx, server, g.Seat, true, &app)
		return e
	}
	return store.ErrHAConflict
}

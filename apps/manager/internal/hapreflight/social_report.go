package hapreflight

import (
	"context"
	"time"

	"supabase-manager/internal/contracts"
)

type loginReader interface {
	HALoginReport(context.Context, contracts.HALoginQuery) (contracts.LoginReport, error)
}

// All seats share one audit log. Never sum snapshots across replicas or
// select between two replies straddling a leadership change.
func collectLoginReport(ctx context.Context, reader loginReader, queries [3]contracts.HALoginQuery) (contracts.LoginReport, error) {
	answers := make(chan contracts.LoginReport, 3)
	for _, q := range queries {
		go func() {
			r, err := reader.HALoginReport(ctx, q)
			if err != nil {
				r = contracts.LoginReport{}
			}
			answers <- r
		}()
	}
	var result contracts.LoginReport
	for range queries {
		select {
		case <-ctx.Done():
			return contracts.LoginReport{}, ctx.Err()
		case r := <-answers:
			if r.Valid() {
				if result.Valid() {
					return contracts.LoginReport{}, ErrPrimaryChanged
				}
				result = r
			}
		}
	}
	if !result.Valid() {
		return contracts.LoginReport{}, ErrPrimaryChanged
	}
	return result, nil
}

func (s Reservations) LoginReport(ctx context.Context, id string) (contracts.LoginReport, error) {
	ctx, cancel := context.WithTimeout(ctx, 21*time.Second)
	defer cancel()
	var empty contracts.LoginReport
	agent, ok := s.Agent.(loginReader)
	if !ok {
		return empty, ErrAppChanged
	}
	primaries, err := s.Store.HAPrimaries(ctx)
	if err != nil {
		return empty, err
	}
	var p contracts.HAPrimary
	for _, row := range primaries {
		if row.ServerID == id && row.State == "running" {
			if p.ID != "" {
				return empty, ErrPrimaryChanged
			}
			p = row
		}
	}
	if p.ID == "" {
		return empty, ErrPrimaryChanged
	}
	d, err := s.Store.HADCS(ctx, p.DCSID)
	if err != nil || d.ID != p.DCSID || d.State != "running" || d.ServerID != id || d.WorkspaceID != p.WorkspaceID || d.ManifestSHA256 != p.ManifestSHA256 {
		return empty, ErrPrimaryChanged
	}
	x, err := s.dcsInputs(ctx, d)
	if err != nil || x.server.State != "prepared" {
		return empty, ErrPrimaryChanged
	}
	ids, err := s.replicaRuns(ctx, p, x.server)
	if err != nil {
		return empty, err
	}
	var queries [3]contracts.HALoginQuery
	for i := range queries {
		queries[i] = contracts.HALoginQuery{PrimaryID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: contracts.HADCSRequest{ID: d.ID, Action: "check", Workspace: workspaceRequest(x.server, x.allocation, x.workspace, i, "check"), Trust: trustRequest(x.trust, x.server, i, "check")}}
	}
	queries[1].StandbyID, queries[2].StandbyID = ids[0], ids[1]
	report, err := collectLoginReport(ctx, agent, queries)
	if err != nil {
		return empty, err
	}
	current, err := s.Store.HAPrimary(ctx, p.ID)
	if err != nil || current != p {
		return empty, ErrPrimaryChanged
	}
	latest, err := s.replicaRuns(ctx, p, x.server)
	if err != nil || latest != ids {
		return empty, ErrPrimaryChanged
	}
	return report, nil
}

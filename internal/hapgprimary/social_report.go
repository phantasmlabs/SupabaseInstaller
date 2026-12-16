package hapgprimary

import (
	"context"
	_ "embed"
	"encoding/json"
	"path/filepath"
	"time"

	"supabase-manager/internal/contracts"
)

//go:embed social_report.py
var socialReportBody string

func (r Runner) LoginReport(ctx context.Context, q contracts.HALoginQuery) (contracts.LoginReport, error) {
	var out contracts.LoginReport
	if !q.ValidAt(time.Now()) || !digest.MatchString(r.Image) || !filepath.IsAbs(r.Root) || filepath.Clean(r.Root) != r.Root || r.Root == "/" {
		return out, unavailable
	}
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	if q.DCS.Workspace.Seat != "A" {
		m.asStandby(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	}
	id, err := m.runningID(ctx, docker)
	if err != nil {
		return out, unavailable
	}
	raw, err := docker(ctx, nil, "container", "exec", id, "python3", "-c", restScript+"\n"+socialReportBody, q.SystemID, m.alias, contracts.LoginSQL())
	if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &out.Days) != nil || !out.Valid() {
		return contracts.LoginReport{}, unavailable
	}
	return out, nil
}

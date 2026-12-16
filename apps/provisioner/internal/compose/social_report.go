package compose

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"supabase-manager/internal/contracts"
)

//go:embed social-audit.sql
var loginReportSQL string

func (r *Runner) LoginReport(ctx context.Context, p ProjectRef) (contracts.LoginReport, error) {
	var result contracts.LoginReport
	args, err := r.psqlArgs(p)
	if err != nil {
		return result, err
	}
	// No caller-provided identifiers, date ranges or SQL.
	query := "BEGIN READ ONLY; SET LOCAL statement_timeout='5s'; SELECT coalesce(json_agg(report),'[]'::json) FROM (" + strings.TrimSuffix(strings.TrimSpace(loginReportSQL), ";") + ") report; COMMIT;"
	raw, err := r.executor.Run(ctx, "docker", append(args, "-X", "-qAt", "-c", query), nil)
	if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &result.Days) != nil || !result.Valid() {
		return contracts.LoginReport{}, errors.New("login report unavailable")
	}
	return result, nil
}

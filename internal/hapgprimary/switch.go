package hapgprimary

import (
	"context"
	_ "embed"
	"path/filepath"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

//go:embed switch.py
var switchBody string

var switchScript = restScript + "\n" + switchBody

// Switch operates only on already running members. It never creates a
// container, reinitializes a data directory, or exports credentials.
func (r Runner) Switch(ctx context.Context, q contracts.HASwitchRequest) error {
	return r.switchMember(ctx, q, docker)
}

func (r Runner) switchMember(ctx context.Context, q contracts.HASwitchRequest, run command) error {
	if ctx.Err() != nil || !q.ValidAt(time.Now()) || !digest.MatchString(r.Image) || !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") {
		return unavailable
	}
	w := q.DCS.Workspace
	m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
	binding := ""
	if w.Seat != "A" {
		standby := contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS}
		m.asStandby(standby)
		binding = standbyBinding(standby)
	}
	id, err := m.runningID(ctx, run)
	if err != nil {
		return err
	}
	_, err = run(ctx, nil, "container", "exec", id, "python3", "-c", switchScript, q.SystemID, m.alias, q.Action, "pg-"+strings.ToLower(q.Leader), "pg-"+strings.ToLower(q.Target), w.Replication, binding)
	if err != nil {
		return unavailable
	}
	return nil
}

func (m *member) runningID(ctx context.Context, run command) (string, error) {
	if !m.environment(ctx, run) {
		return "", unavailable
	}
	raw, err := run(ctx, nil, "container", "ls", "--no-trunc", "--filter", "label="+m.owner+"="+m.label, "--format", "{{.ID}}")
	id := strings.TrimSpace(string(raw))
	if err != nil || !dockerID.MatchString(id) {
		return "", unavailable
	}
	c, ok := m.inspect(ctx, run, id)
	if !ok || !c.State.Running || !m.matches(c) {
		return "", unavailable
	}

	return id, nil
}

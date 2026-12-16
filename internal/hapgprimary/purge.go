package hapgprimary

import (
	"context"
	"strings"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgseed"
	"supabase-manager/internal/haworkspace"
)

func (r Runner) Purge(ctx context.Context, q contracts.HAPurgeRequest) error {
	w := q.Workspace
	d := contracts.HADCSRequest{Workspace: w}
	key, label := standbyOwner, standbyBinding(contracts.HAStandbyRequest{DCS: d, SeedID: q.SeedID, SystemID: q.SystemID})
	if w.Seat == "A" {
		key, label = hapgseed.VolumeOwner(contracts.HASeedRequest{ID: q.SeedID, DCS: d}, r.SeedImage)
	}
	return haworkspace.Purge(ctx, r.Root, q, r.SeedImage, label, func(claimed, resume, remove bool) error {
		return purgeVolumes(ctx, docker, w, key, label, claimed, resume, remove)
	})
}

func purgeVolumes(ctx context.Context, run command, w contracts.HAWorkspaceRequest, key, label string, claimed, resume, remove bool) error {
	// No force, prefix deletion or prune. Recovery and backup volumes are not
	// members of this pair even when a project prefix happens to match.
	// Check the actual member as well as the durable stop record.
	raw, e := run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "name=^/"+w.Scope+"-dcs-"+strings.ToLower(w.Seat)+"$")
	if e != nil || len(raw) != 0 {
		return unavailable
	}
	var present []string
	for _, kind := range []string{"data", "config"} {
		name := w.Scope + "-" + kind + "-" + strings.ToLower(w.Seat)

		raw, e := run(ctx, nil, "volume", "ls", "--quiet", "--filter", "name=^"+name+"$")
		found := strings.TrimSpace(string(raw))
		if e != nil || ctx.Err() != nil {
			return unavailable
		}
		if found == "" && (!claimed || resume) {
			continue
		}
		if !claimed || found != name || !detachedRewindVolume(ctx, run, name, key, label) {
			return unavailable
		}
		present = append(present, name)
	}
	if remove {
		for _, name := range present {
			if !detachedRewindVolume(ctx, run, name, key, label) {
				return unavailable
			}
			raw, e := run(ctx, nil, "volume", "rm", name)
			if e != nil || strings.TrimSpace(string(raw)) != name {
				return unavailable
			}
		}
		return purgeVolumes(ctx, run, w, key, label, false, true, false)
	}
	return ctx.Err()
}

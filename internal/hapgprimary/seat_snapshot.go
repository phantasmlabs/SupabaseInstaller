package hapgprimary

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgseed"
	"supabase-manager/internal/haworkspace"
)

// WithStoppedSeat holds the same Agent lock as start and purge. Never accept
// a destructive request, a partially purged workspace or a container mount.
func (r Runner) WithStoppedSeat(ctx context.Context, q contracts.HAPurgeRequest, read func(workspace, data, config string) error) error {
	if q.Action != "probe" || !q.Valid() || !digest.MatchString(r.SeedImage) || read == nil {
		return unavailable
	}
	w := q.Workspace
	d := contracts.HADCSRequest{Workspace: w}
	key, label := standbyOwner, standbyBinding(contracts.HAStandbyRequest{DCS: d, SeedID: q.SeedID, SystemID: q.SystemID})
	if w.Seat == "A" {
		key, label = hapgseed.VolumeOwner(contracts.HASeedRequest{ID: q.SeedID, DCS: d}, r.SeedImage)
	}
	captured := false
	err := haworkspace.Purge(ctx, r.Root, q, r.SeedImage, label, func(claimed, resume, remove bool) error {
		if !claimed || resume || remove {
			return unavailable
		}
		before, err := seatPaths(ctx, docker, w, key, label)
		if err != nil {
			return err
		}
		if err := read(filepath.Join(r.Root, ".ha-work-"+w.NodeID, w.ID), before[0], before[1]); err != nil {
			return err
		}
		after, err := seatPaths(ctx, docker, w, key, label)
		if err != nil || before != after {
			return unavailable
		}
		captured = true
		return nil
	})
	if err != nil || !captured {
		return unavailable
	}
	return nil
}

func seatPaths(ctx context.Context, run command, w contracts.HAWorkspaceRequest, key, label string) ([2]string, error) {
	var paths [2]string
	if purgeVolumes(ctx, run, w, key, label, true, false, false) != nil {
		return paths, unavailable
	}
	for i, kind := range []string{"data", "config"} {
		name := w.Scope + "-" + kind + "-" + strings.ToLower(w.Seat)
		raw, err := run(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
		var v struct {
			Name, Mountpoint string
			Labels           map[string]string
		}
		if err != nil || json.Unmarshal(raw, &v) != nil || v.Name != name || v.Labels[key] != label || !filepath.IsAbs(v.Mountpoint) || filepath.Clean(v.Mountpoint) != v.Mountpoint || filepath.Base(v.Mountpoint) != "_data" || filepath.Base(filepath.Dir(v.Mountpoint)) != name {
			return paths, unavailable
		}
		paths[i] = v.Mountpoint
	}
	return paths, nil
}

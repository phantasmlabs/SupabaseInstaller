package store

import (
	"context"
	"time"

	"supabase-manager/internal/contracts"
)

// Resolve the original node from the immutable manifest, never from a request.
const standbyQuery = "SELECT " + serverColumns + `,b.id,b.primary_id,b.seat,b.state,b.created_at_ns,b.updated_at_ns,r.seed_id,r.dcs_id,p.system_id,p.workspace_id,p.manifest_sha256` + serverFrom + `
 JOIN ha_primaries r ON r.server_id=s.id
 JOIN ha_seeds p ON p.id=r.seed_id AND p.server_id=s.id
 JOIN ha_standbys b ON b.primary_id=r.id`

func scanHAStandby(row interface{ Scan(...any) error }) (contracts.HAStandby, error) {
	var b contracts.HAStandby
	var created, updated int64
	server, _, err := scanHAServer(row, &b.ID, &b.PrimaryID, &b.Seat, &b.State, &created, &updated, &b.SeedID, &b.DCSID, &b.SystemID, &b.WorkspaceID, &b.ManifestSHA256)
	if err != nil {
		return contracts.HAStandby{}, err
	}
	if (b.Seat != "B" && b.Seat != "C") || !contracts.ValidPGSystemID(b.SystemID) || server.ManifestSHA256 != b.ManifestSHA256 {
		return contracts.HAStandby{}, ErrHAConflict
	}
	b.ServerID, b.NodeID = server.ID, server.Members[b.Seat[0]-'A'].NodeID
	b.CreatedAt, b.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	return b, nil
}

func (s *Store) HAStandbys(ctx context.Context) ([]contracts.HAStandby, error) {
	rows, err := s.db.QueryContext(ctx, standbyQuery+" WHERE b.state<>'stopped' ORDER BY b.created_at_ns DESC,b.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAStandby{}
	for rows.Next() {
		b, err := scanHAStandby(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

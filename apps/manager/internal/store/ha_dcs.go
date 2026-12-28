package store

import (
	"context"
	"time"

	"supabase-manager/internal/contracts"
)

// The immutable manifest supplies the seat identities. No certificate material,
// credentials or deployment commands belong in the DCS journal.
const dcsQuery = "SELECT " + serverColumns + `,d.id,d.server_id,d.workspace_id,d.trust_id,d.manifest_sha256,d.state,
 d.created_at_ns,d.updated_at_ns,d.a_state,d.b_state,d.c_state` + serverFrom + " JOIN ha_dcs d ON d.server_id=s.id"

func scanHADCS(row interface{ Scan(...any) error }) (contracts.HADCS, error) {
	var d contracts.HADCS
	var created, updated int64
	server, _, err := scanHAServer(row, &d.ID, &d.ServerID, &d.WorkspaceID, &d.TrustID, &d.ManifestSHA256, &d.State, &created, &updated,
		&d.Members[0].State, &d.Members[1].State, &d.Members[2].State)
	if err != nil {
		return contracts.HADCS{}, err
	}
	d.CreatedAt, d.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	if d.ManifestSHA256 != server.ManifestSHA256 || d.CreatedAt.Before(server.CreatedAt) || d.State != "stopped" && server.State != "prepared" {
		return contracts.HADCS{}, ErrHAConflict
	}
	for i, m := range server.Members {
		d.Members[i].Seat, d.Members[i].NodeID = m.Seat, m.NodeID
	}
	return d, nil
}

func (s *Store) HADCS(ctx context.Context, id string) (contracts.HADCS, error) {
	return scanHADCS(s.db.QueryRowContext(ctx, dcsQuery+" WHERE d.id=?", id))
}

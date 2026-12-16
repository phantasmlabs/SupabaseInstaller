package store

import (
	"context"
	"database/sql"
	"errors"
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

func (s *Store) HADCSs(ctx context.Context) ([]contracts.HADCS, error) {
	rows, err := s.db.QueryContext(ctx, dcsQuery+" WHERE d.state<>'stopped' ORDER BY d.created_at_ns DESC,d.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HADCS{}
	for rows.Next() {
		d, err := scanHADCS(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Recheck the identities after Agent calls, under the same write lock as
// receipt publication. Shutdown never depends on credentials still being live.
func checkDCSInputs(ctx context.Context, tx *sql.Tx, d contracts.HADCS) error {
	now := time.Now()
	for _, entry := range []struct {
		k  haDeliveryKind
		id string
	}{{trustKind, d.TrustID}, {workspaceKind, d.WorkspaceID}} {
		r, err := entry.k.scan(tx.QueryRowContext(ctx, entry.k.query()+" WHERE t.id=?", entry.id))
		if errors.Is(err, ErrNotFound) {
			return ErrHAConflict
		}
		if err != nil {
			return err
		}
		if r.receipt.ServerID != d.ServerID || r.receipt.ManifestSHA256 != d.ManifestSHA256 || r.receipt.State != entry.k.complete || d.CreatedAt.Before(r.receipt.UpdatedAt) {
			return ErrHAConflict
		}
		if !entry.k.expiring {
			continue
		}
		if !r.receipt.ExpiresAt.After(now.Add(10 * time.Minute)) {
			return ErrHAConflict
		}
		for i, m := range r.server.Members {
			if m.Seat != d.Members[i].Seat || m.NodeID != d.Members[i].NodeID {
				return ErrHAConflict
			}
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_nodes WHERE id=? AND generation=? AND state='active'
 AND capability_version>=2 AND last_seen_ns>? AND last_seen_ns<=?)`, m.NodeID, m.Generation, now.Add(-haSampleLifetime).UnixNano(), now.UnixNano()).Scan(&active); err != nil {
				return err
			}
			if !active {
				return ErrHAConflict
			}
		}
	}
	return nil
}

func (s *Store) BeginHADCS(ctx context.Context, d contracts.HADCS) error {
	if !haID.MatchString(d.ID) || d.ID == d.ServerID || d.ID == d.WorkspaceID || d.ID == d.TrustID || d.WorkspaceID == d.TrustID ||
		d.State != "starting" || !validNodeTime(d.CreatedAt) || !validNodeTime(d.UpdatedAt) || d.UpdatedAt.Before(d.CreatedAt) || d.UpdatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	for _, m := range d.Members {
		if m.State != "pending" {
			return ErrHAConflict
		}
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, d.ServerID); err != nil {
			return err
		}
		if err := checkDCSInputs(ctx, tx, d); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_dcs(id,server_id,workspace_id,trust_id,manifest_sha256,state,created_at_ns,updated_at_ns,a_state,b_state,c_state)
 VALUES(?,?,?,?,?,'starting',?,?,'pending','pending','pending') ON CONFLICT DO NOTHING`, d.ID, d.ServerID, d.WorkspaceID, d.TrustID, d.ManifestSHA256, d.CreatedAt.UnixNano(), d.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}

func sameDCS(a, b contracts.HADCS) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) || !a.UpdatedAt.Equal(b.UpdatedAt) {
		return false
	}
	a.CreatedAt, a.UpdatedAt = b.CreatedAt, b.UpdatedAt
	return a == b
}

func validDCSUpdate(from, to contracts.HADCS) bool {
	if !validNodeTime(to.UpdatedAt) || to.UpdatedAt.Before(from.UpdatedAt) || to.UpdatedAt.After(time.Now()) {
		return false
	}
	var advance, complete string
	switch {
	case (from.State == "starting" || from.State == "running") && to.State == "stopping":
		// Keep pending seats. A lost start reply is not evidence of a stopped container.
		if from.Members != to.Members {
			return false
		}
	case from.State == "starting" && (to.State == "starting" || to.State == "running"):
		advance, complete = "started", "running"
	case from.State == "stopping" && (to.State == "stopping" || to.State == "stopped"):
		advance, complete = "stopped", "stopped"
	default:
		return false
	}
	for i, m := range to.Members {
		if m.State != advance && (to.State == complete || m.State != from.Members[i].State) {
			return false
		}
		from.Members[i].State = m.State
	}
	from.State, from.UpdatedAt = to.State, to.UpdatedAt
	return sameDCS(from, to)
}

func (s *Store) UpdateHADCS(ctx context.Context, before, after contracts.HADCS) error {
	if !validDCSUpdate(before, after) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		saved, err := scanHADCS(tx.QueryRowContext(ctx, dcsQuery+" WHERE d.id=?", before.ID))
		if err != nil {
			return err
		}
		if !sameDCS(saved, before) {
			return ErrHAConflict
		}
		if after.State == "running" {
			if err := checkDCSInputs(ctx, tx, after); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_dcs SET state=?,updated_at_ns=?,a_state=?,b_state=?,c_state=? WHERE id=? AND state=? AND updated_at_ns=?`,
			after.State, after.UpdatedAt.UnixNano(), after.Members[0].State, after.Members[1].State, after.Members[2].State, before.ID, before.State, before.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}

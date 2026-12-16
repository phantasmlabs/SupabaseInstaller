package store

import (
	"context"
	"database/sql"
	"time"

	"supabase-manager/internal/contracts"
)

const switchQuery = `SELECT h.id,r.server_id,h.primary_id,p.system_id,h.leader,h.target,h.state,h.created_at_ns,h.updated_at_ns
 FROM ha_switches h JOIN ha_primaries r ON h.primary_id=r.id JOIN ha_seeds p ON p.id=r.seed_id WHERE h.state<>'closed'`

func (s *Store) HASwitches(ctx context.Context) ([]contracts.HASwitch, error) {
	return s.listHASwitches(ctx, "")
}

// Do not probe Agents for live operations, including another Manager's
// claim. The final transaction rechecks the lease and membership.
func (s *Store) PendingHASwitches(ctx context.Context) ([]contracts.HASwitch, error) {
	return s.listHASwitches(ctx, ` AND h.state='switching' AND (h.claimed=0 OR h.updated_at_ns<?)
 AND NOT EXISTS (SELECT 1 FROM ha_maintenance m WHERE m.server_id=r.server_id)`, time.Now().Add(-haSwitchLease).UnixNano())
}

func (s *Store) listHASwitches(ctx context.Context, filter string, args ...any) ([]contracts.HASwitch, error) {
	rows, err := s.db.QueryContext(ctx, switchQuery+filter+" ORDER BY h.created_at_ns DESC,h.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HASwitch{}
	for rows.Next() {
		var h contracts.HASwitch
		var c, u int64
		if err := rows.Scan(&h.ID, &h.ServerID, &h.PrimaryID, &h.SystemID, &h.Leader, &h.Target, &h.State, &c, &u); err != nil {
			return nil, err
		}
		h.CreatedAt, h.UpdatedAt = time.Unix(0, c).UTC(), time.Unix(0, u).UTC()
		out = append(out, h)
	}
	return out, rows.Err()
}

// A crashed caller leaves the topology pinned. Only its execution lease
// expires, never the switch intent. A retry always fences the previous epoch.
const haSwitchLease = 4 * time.Minute

func (s *Store) ClaimHASwitch(ctx context.Context, before, h contracts.HASwitch, standbys [2]string) error {
	now := time.Now()
	if !haID.MatchString(h.ID) || h.State != "switching" || !validNodeTime(h.UpdatedAt) || h.UpdatedAt.After(now) || h.UpdatedAt.Before(now.Add(-10*time.Second)) ||
		!((h.Leader == "A" && (h.Target == "B" || h.Target == "C")) || ((h.Leader == "B" || h.Leader == "C") && h.Target == "A")) {
		return ErrHAConflict
	}
	if before.ID == "" {
		if h.Leader != "A" || !h.CreatedAt.Equal(h.UpdatedAt) {
			return ErrHAConflict
		}
	} else {
		expected := before
		expected.State, expected.UpdatedAt = "switching", h.UpdatedAt
		if before.State == "active" {
			expected.Target = "A"
		}
		if h != expected || !h.UpdatedAt.After(before.UpdatedAt) {
			return ErrHAConflict
		}
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, h.ServerID); err != nil {
			return err
		}
		p, err := scanHAPrimary(tx.QueryRowContext(ctx, primaryQuery+" WHERE r.id=?", h.PrimaryID))
		if err != nil {
			return err
		}
		if p.ServerID != h.ServerID || p.SystemID != h.SystemID || p.State != "running" {
			return ErrHAConflict
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM ha_standbys
 WHERE primary_id=? AND state='running' AND ((seat='B' AND id=?) OR (seat='C' AND id=?))`, p.ID, standbys[0], standbys[1]).Scan(&count); err != nil {
			return err
		}
		if count != 2 {
			return ErrHAConflict
		}
		if before.ID == "" {
			return haChanged(tx.ExecContext(ctx, `INSERT INTO ha_switches(id,primary_id,leader,target,state,claimed,created_at_ns,updated_at_ns)
 VALUES(?,?,'A',?,'switching',1,?,?) ON CONFLICT DO NOTHING`,
				h.ID, p.ID, h.Target, h.CreatedAt.UnixNano(), h.UpdatedAt.UnixNano()))
		}
		return haChanged(tx.ExecContext(ctx, `UPDATE ha_switches SET target=?,state='switching',claimed=1,updated_at_ns=?
 WHERE id=? AND primary_id=? AND leader=? AND target=? AND state=? AND state<>'closed'
 AND created_at_ns=? AND updated_at_ns=? AND (claimed=0 OR updated_at_ns<?)`,
			h.Target, h.UpdatedAt.UnixNano(), h.ID, h.PrimaryID, before.Leader, before.Target, before.State,
			before.CreatedAt.UnixNano(), before.UpdatedAt.UnixNano(), now.Add(-haSwitchLease).UnixNano()))
	})
}

// Passing the same value releases a failed attempt for immediate retry.
func (s *Store) FinishHASwitch(ctx context.Context, before, h contracts.HASwitch) error {
	if before.State != "switching" {
		return ErrHAConflict
	}
	if before != h {
		expected := before
		expected.Leader, expected.Target, expected.State, expected.UpdatedAt = h.Leader, h.Leader, "active", h.UpdatedAt
		if h.Leader == "A" {
			expected.State = "closed"
		}
		if h != expected || h.Leader != before.Leader && h.Leader != before.Target || !h.UpdatedAt.After(before.UpdatedAt) || h.UpdatedAt.After(time.Now()) {
			return ErrHAConflict
		}
	}
	return haChanged(s.db.ExecContext(ctx, `UPDATE ha_switches SET leader=?,target=?,state=?,claimed=0,updated_at_ns=?
 WHERE id=? AND primary_id=? AND leader=? AND target=? AND state='switching'
 AND claimed=1 AND updated_at_ns=? AND created_at_ns=?
 AND EXISTS(SELECT 1 FROM ha_primaries r JOIN ha_seeds p ON r.seed_id=p.id
            WHERE r.id=ha_switches.primary_id AND r.server_id=? AND p.system_id=?)`,
		h.Leader, h.Target, h.State, h.UpdatedAt.UnixNano(), h.ID, h.PrimaryID, before.Leader, before.Target,
		before.UpdatedAt.UnixNano(), before.CreatedAt.UnixNano(), h.ServerID, h.SystemID))
}

// ConfirmHASwitch only records the original requested destination after
// all three Agents confirmed its sealed epoch. Never steal a live claim.
func (s *Store) ConfirmHASwitch(ctx context.Context, h contracts.HASwitch, ids [2]string) error {
	now := time.Now().UTC()
	if h.State != "switching" || !now.After(h.UpdatedAt) || !((h.Leader == "A" && (h.Target == "B" || h.Target == "C")) || ((h.Leader == "B" || h.Leader == "C") && h.Target == "A")) {
		return ErrHAConflict
	}
	state := "active"
	if h.Target == "A" {
		state = "closed"
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, h.ServerID); err != nil {
			return err
		}
		// Reclaim and finish in one transaction. A crash cannot leave a new
		// persisted epoch which no Agent has sealed.
		if err := haChanged(tx.ExecContext(ctx, `UPDATE ha_switches SET claimed=1,updated_at_ns=?
 WHERE id=? AND primary_id=? AND leader=? AND target=? AND state='switching'
 AND created_at_ns=? AND updated_at_ns=? AND (claimed=0 OR updated_at_ns<?)
 AND EXISTS(SELECT 1 FROM ha_primaries r JOIN ha_seeds p ON r.seed_id=p.id
            WHERE r.id=ha_switches.primary_id AND r.server_id=? AND p.system_id=? AND r.state='running')
 AND (SELECT count(*) FROM ha_standbys WHERE primary_id=ha_switches.primary_id AND state='running'
      AND ((seat='B' AND id=?) OR (seat='C' AND id=?)))=2`,
			now.UnixNano(), h.ID, h.PrimaryID, h.Leader, h.Target, h.CreatedAt.UnixNano(), h.UpdatedAt.UnixNano(), now.Add(-haSwitchLease).UnixNano(), h.ServerID, h.SystemID, ids[0], ids[1])); err != nil {
			return err
		}
		return haChanged(tx.ExecContext(ctx, `UPDATE ha_switches SET leader=target,state=?,claimed=0 WHERE id=? AND claimed=1 AND updated_at_ns=?`, state, h.ID, now.UnixNano()))
	})
}

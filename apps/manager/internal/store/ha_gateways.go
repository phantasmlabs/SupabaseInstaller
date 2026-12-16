package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"supabase-manager/internal/contracts"
)

const gatewayQuery = `SELECT g.id,g.primary_id,r.server_id,g.seat,g.per_seat,g.local_only,g.apps_json,g.state,g.created_at_ns,g.updated_at_ns
 FROM ha_gateways g JOIN ha_primaries r ON g.primary_id=r.id`

func scanHAGateway(row interface{ Scan(...any) error }) (contracts.HAGateway, error) {
	var g contracts.HAGateway
	var raw string
	var created, updated int64
	err := row.Scan(&g.ID, &g.PrimaryID, &g.ServerID, &g.Seat, &g.PerSeat, &g.LocalOnly, &raw, &g.State, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	if err != nil {
		return g, err
	}
	if json.Unmarshal([]byte(raw), &g.Apps) != nil {
		return g, ErrHAConflict
	}
	g.CreatedAt, g.UpdatedAt = time.Unix(0, created).UTC(), time.Unix(0, updated).UTC()
	prev := ""
	for _, a := range g.Apps {
		if a.PrimaryID != g.PrimaryID || a.ServerID != g.ServerID || a.State != "running" || a.Seat <= prev || a.UpdatedAt.After(g.CreatedAt) {
			return g, ErrHAConflict
		}
		prev = a.Seat
		if a.Seat == g.Seat {
			g.NodeID = a.NodeID
		}
	}
	if g.NodeID == "" || g.LocalOnly && (!g.PerSeat || len(g.Apps) != 1) {
		return g, ErrHAConflict
	}
	return g, nil
}

func (s *Store) HAGateway(ctx context.Context, id string) (contracts.HAGateway, error) {
	return scanHAGateway(s.db.QueryRowContext(ctx, gatewayQuery+" WHERE g.id=?", id))
}

func (s *Store) HAGateways(ctx context.Context) ([]contracts.HAGateway, error) {
	rows, err := s.db.QueryContext(ctx, gatewayQuery+" WHERE g.state<>'stopped' ORDER BY g.created_at_ns DESC,g.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAGateway{}
	for rows.Next() {
		g, err := scanHAGateway(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Re-read every receipt in the same transaction as the gateway claim.
// Comparing just the seat names could accidentally adopt a replacement app.
func checkGatewayInputs(ctx context.Context, tx *sql.Tx, g contracts.HAGateway) error {
	var switching bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=? AND state='switching')`, g.PrimaryID).Scan(&switching); err != nil {
		return err
	}
	if switching {
		return ErrHAConflict
	}
	rows, err := tx.QueryContext(ctx, appQuery+" WHERE b.primary_id=? AND b.state<>'stopped' ORDER BY b.seat", g.PrimaryID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var local contracts.HAApp
	index := 0
	for rows.Next() {
		a, err := scanHAApp(rows)
		if err != nil {
			return err
		}
		if g.LocalOnly && a.Seat != g.Seat {
			continue
		}
		if index >= len(g.Apps) || a != g.Apps[index] || a.State != "running" || a.ServerID != g.ServerID || a.UpdatedAt.After(g.CreatedAt) || a.ID == g.ID || a.SeedID == g.ID || a.DCSID == g.ID || a.WorkspaceID == g.ID {
			return ErrHAConflict
		}
		if a.Seat == g.Seat {
			local = a
		}
		index++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if index != len(g.Apps) || local.ID == "" || local.NodeID != g.NodeID {
		return ErrHAConflict
	}
	return checkAppInputs(ctx, tx, local)
}

func (s *Store) BeginHAGateway(ctx context.Context, g contracts.HAGateway) error {
	if !g.PerSeat || !haID.MatchString(g.ID) || g.ID == g.PrimaryID || g.ID == g.ServerID || g.State != "starting" || !validNodeTime(g.CreatedAt) || !g.CreatedAt.Equal(g.UpdatedAt) || g.CreatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, g.ServerID); err != nil {
			return err
		}
		if err := checkGatewayInputs(ctx, tx, g); err != nil {
			return err
		}
		raw, err := json.Marshal(g.Apps)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO ha_gateways(id,primary_id,seat,per_seat,local_only,apps_json,state,created_at_ns,updated_at_ns)
   VALUES(?,?,?,?,?,?,'starting',?,?) ON CONFLICT DO NOTHING`, g.ID, g.PrimaryID, g.Seat, g.PerSeat, g.LocalOnly, string(raw), g.CreatedAt.UnixNano(), g.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}

func (s *Store) UpdateHAGateway(ctx context.Context, before, after contracts.HAGateway) error {
	if !validNodeTime(after.UpdatedAt) || after.UpdatedAt.Before(before.UpdatedAt) || after.UpdatedAt.After(time.Now()) {
		return ErrHAConflict
	}
	switch {
	case before.State == "starting" && after.State == "running":
	case (before.State == "starting" || before.State == "running") && after.State == "stopping":
	case before.State == "stopping" && after.State == "stopped":
	default:
		return ErrHAConflict
	}
	expected := before
	expected.State, expected.UpdatedAt = after.State, after.UpdatedAt
	if !reflect.DeepEqual(expected, after) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		current, err := scanHAGateway(tx.QueryRowContext(ctx, gatewayQuery+" WHERE g.id=?", before.ID))
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, before) {
			return ErrHAConflict
		}
		if after.State == "running" {
			if _, err := tx.ExecContext(ctx, `UPDATE ha_rollout_seats SET drained_id='' WHERE primary_id=? AND (seat=? OR ?=0)`, after.PrimaryID, after.Seat, after.LocalOnly); err != nil {
				return err
			}
			if err := checkGatewayInputs(ctx, tx, after); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_gateways SET state=?,updated_at_ns=? WHERE id=? AND state=? AND updated_at_ns=?`, after.State, after.UpdatedAt.UnixNano(), before.ID, before.State, before.UpdatedAt.UnixNano())
		return haChanged(result, err)
	})
}

// ReserveRolloutDrain commits the stopping intent only while the verified
// peer and the target still belong to the reviewed rollout. Concurrent
// guarded drains cannot both take the last two seats out of service.
func (s *Store) ReserveRolloutDrain(ctx context.Context, g, peer contracts.HAGateway, name, target string) (contracts.HAGateway, error) {
	if g.State != "running" || peer.State != "running" || !g.LocalOnly || !peer.LocalOnly || g.Seat == peer.Seat || g.PrimaryID != peer.PrimaryID || g.ServerID != peer.ServerID {
		return contracts.HAGateway{}, ErrHAConflict
	}
	next := g
	next.State = "stopping"
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		for _, expected := range []contracts.HAGateway{g, peer} {
			current, err := scanHAGateway(tx.QueryRowContext(ctx, gatewayQuery+" WHERE g.id=?", expected.ID))
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, expected) {
				return ErrHAConflict
			}
		}
		next.UpdatedAt = time.Now().UTC()
		res, err := tx.ExecContext(ctx, `UPDATE ha_gateways SET state='stopping',updated_at_ns=? WHERE id=? AND state='running'
 AND NOT EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=? AND state='switching')
 AND EXISTS(SELECT 1 FROM ha_rollout_seats c JOIN ha_function_versions f ON f.server_id=c.server_id AND f.name=c.name AND f.sha256=c.target AND f.active=1
 JOIN ha_apps a ON a.primary_id=c.primary_id AND a.seat=c.seat AND a.state='running'
 JOIN ha_app_releases r ON r.app_id=a.id AND r.name=c.name AND r.sha256<>c.target
 WHERE c.primary_id=? AND c.seat=? AND c.name=? AND c.target=? AND c.gateway=1
 AND NOT EXISTS(SELECT 1 FROM ha_scale_batches b WHERE b.server_id=c.server_id))
 AND NOT EXISTS(SELECT 1 FROM ha_rollout_seats c WHERE c.primary_id=? AND c.gateway=1 AND NOT EXISTS(
 SELECT 1 FROM ha_gateways other WHERE other.primary_id=c.primary_id AND other.seat=c.seat AND other.local_only=1 AND other.state='running'))`,
			next.UpdatedAt.UnixNano(), g.ID, g.PrimaryID, g.PrimaryID, g.Seat, name, target, g.PrimaryID)
		if err := haChanged(res, err); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, "UPDATE ha_rollout_seats SET drained_id=? WHERE primary_id=? AND seat=?", g.ID, g.PrimaryID, g.Seat)
		return haChanged(res, err)
	})
	if err != nil {
		return contracts.HAGateway{}, err
	}
	return next, nil
}

// ReserveRolloutRestart only stops the app captured by the drained gateway.
// A retry after replacement may verify the new app but never stop it.
func (s *Store) ReserveRolloutRestart(ctx context.Context, g, peer contracts.HAGateway, name, target string) (contracts.HAApp, error) {
	var stop contracts.HAApp
	if !g.LocalOnly || len(g.Apps) != 1 || g.State != "stopped" || !peer.LocalOnly || peer.State != "running" || g.Seat == peer.Seat || g.PrimaryID != peer.PrimaryID || g.ServerID != peer.ServerID {
		return stop, ErrHAConflict
	}
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, g.ServerID); err != nil {
			return err
		}
		for _, expected := range []contracts.HAGateway{g, peer} {
			current, err := scanHAGateway(tx.QueryRowContext(ctx, gatewayQuery+" WHERE g.id=?", expected.ID))
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, expected) {
				return ErrHAConflict
			}
		}
		var ok bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_rollout_seats c JOIN ha_function_versions f ON f.server_id=c.server_id AND f.name=c.name AND f.sha256=c.target AND f.active=1
 JOIN ha_primaries p ON p.id=c.primary_id AND p.state='running'
 WHERE NOT EXISTS(SELECT 1 FROM ha_scale_batches b WHERE b.server_id=c.server_id)
 AND c.drained_id=? AND c.name=? AND c.target=? AND c.primary_id=? AND c.seat=?
 AND NOT EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=c.primary_id AND state='switching')
 AND NOT EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=c.primary_id AND seat=c.seat AND state<>'stopped'))`, g.ID, name, target, g.PrimaryID, g.Seat).Scan(&ok)
		if err != nil {
			return err
		}
		if !ok {
			return ErrHAConflict
		}
		a, err := scanHAApp(tx.QueryRowContext(ctx, appQuery+" WHERE b.id=?", g.Apps[0].ID))
		if err != nil {
			return err
		}
		if a.State == "stopped" {
			return nil
		}
		if a != g.Apps[0] || a.State != "running" {
			return ErrHAConflict
		}
		// An inverse rollout can find the original app still serving the
		// desired release. Resume will verify its entire pin set before routing.
		var current string
		if err := tx.QueryRowContext(ctx, "SELECT sha256 FROM ha_app_releases WHERE app_id=? AND name=?", a.ID, name).Scan(&current); err != nil {
			return err
		}
		if current == target {
			return nil
		}
		stop = a
		stop.State, stop.UpdatedAt = "stopping", time.Now().UTC()
		res, err := tx.ExecContext(ctx, `UPDATE ha_apps SET state='stopping',updated_at_ns=? WHERE id=? AND state='running'`, stop.UpdatedAt.UnixNano(), a.ID)
		return haChanged(res, err)
	})
	return stop, err
}

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

const stageColumns = "id,reservation_id,state,created_at_ns,updated_at_ns,expires_at_ns,members_json,reservation_json"

// validStage checks immutable bindings and consistency of aggregate and
// per-seat progress. Cleanup remains valid after the planning lease expires.
func validStage(a contracts.HAStage, r contracts.HAReservation) bool {
	if !haID.MatchString(a.ID) || a.ReservationID != r.ID || !validNodeTime(a.CreatedAt) || !validNodeTime(a.UpdatedAt) ||
		a.CreatedAt.Before(r.CreatedAt) || !a.CreatedAt.Before(r.ExpiresAt) || !a.ExpiresAt.Equal(r.ExpiresAt) || a.UpdatedAt.Before(a.CreatedAt) {
		return false
	}
	if (a.State == "staging" || a.State == "staged") && !a.UpdatedAt.Before(a.ExpiresAt) {
		return false
	}
	for i, m := range a.Members {
		if m.Seat != string(rune('A'+i)) || m.NodeID != r.Plan.Members[i].NodeID || !nodeidentity.ValidFingerprint(m.SHA256) {
			return false
		}
		switch a.State {
		case "staging", "discarding":
			if m.State != "pending" && m.State != "staged" && m.State != "verified" && !(a.State == "discarding" && m.State == "discarded") {
				return false
			}
		case "staged":
			if m.State != "verified" {
				return false
			}
		case "discarded":
			if m.State != "discarded" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (s *Store) BeginHAStage(ctx context.Context, r contracts.HAReservation, a contracts.HAStage) error {
	if a.State != "staging" || !validStage(a, r) {
		return ErrHAConflict
	}
	for _, m := range a.Members {
		if m.State != "pending" {
			return ErrHAConflict
		}
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		original, err := checkHAReservationTx(ctx, tx, r)
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(original)
		if err != nil {
			return err
		}
		fresh, err := json.Marshal(r.Report)
		if err != nil {
			return ErrHAConflict
		}
		members, err := json.Marshal(a.Members)
		if err != nil {
			return err
		}
		if !a.ExpiresAt.After(time.Now()) {
			return ErrNotFound
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO ha_stages(`+stageColumns+`,fresh_report_json) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			a.ID, a.ReservationID, a.State, a.CreatedAt.UnixNano(), a.UpdatedAt.UnixNano(), a.ExpiresAt.UnixNano(), string(members), string(snapshot), string(fresh))
		return haChanged(res, err)
	})
}

func haChanged(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrHAConflict
	}
	return err
}

func scanHAStage(row interface{ Scan(...any) error }) (contracts.HAStage, contracts.HAReservation, error) {
	var a contracts.HAStage
	var r contracts.HAReservation
	var created, updated, expires int64
	var members, snapshot string
	err := row.Scan(&a.ID, &a.ReservationID, &a.State, &created, &updated, &expires, &members, &snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return a, r, ErrNotFound
	}
	if err != nil {
		return a, r, err
	}
	a.CreatedAt = time.Unix(0, created).UTC()
	a.UpdatedAt = time.Unix(0, updated).UTC()
	a.ExpiresAt = time.Unix(0, expires).UTC()
	if json.Unmarshal([]byte(snapshot), &r) != nil || json.Unmarshal([]byte(members), &a.Members) != nil || !validHAEvidence(r) || !validStage(a, r) {
		return contracts.HAStage{}, contracts.HAReservation{}, ErrHAConflict
	}
	return a, r, nil
}

// HAStages includes unfinished expired attempts so a restarted Manager can
// finish cleanup. A discarded attempt's identity stays reserved forever.
func (s *Store) HAStages(ctx context.Context) ([]contracts.HAStage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+stageColumns+` FROM ha_stages WHERE state<>'discarded' ORDER BY created_at_ns DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contracts.HAStage{}
	for rows.Next() {
		a, _, err := scanHAStage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) HAStage(ctx context.Context, id string) (contracts.HAStage, contracts.HAReservation, error) {
	return readHAStage(ctx, s.db, id)
}

func readHAStage(ctx context.Context, db rowQuerier, id string) (contracts.HAStage, contracts.HAReservation, error) {
	return scanHAStage(db.QueryRowContext(ctx, `SELECT `+stageColumns+` FROM ha_stages WHERE id=?`, id))
}

func sameHAStage(a, b contracts.HAStage) bool {
	return a.ID == b.ID && a.ReservationID == b.ReservationID && a.State == b.State && a.Members == b.Members &&
		a.CreatedAt.Equal(b.CreatedAt) && a.UpdatedAt.Equal(b.UpdatedAt) && a.ExpiresAt.Equal(b.ExpiresAt)
}

func validStageUpdate(from, to contracts.HAStage) bool {
	if from.ID != to.ID || from.ReservationID != to.ReservationID || !from.CreatedAt.Equal(to.CreatedAt) ||
		!from.ExpiresAt.Equal(to.ExpiresAt) || to.UpdatedAt.Before(from.UpdatedAt) {
		return false
	}
	switch from.State {
	case "staging":
		if to.State != "staging" && to.State != "staged" && to.State != "discarding" {
			return false
		}
	case "staged":
		if to.State != "discarding" {
			return false
		}
	case "discarding":
		if to.State != "discarding" && to.State != "discarded" {
			return false
		}
	default:
		return false
	}
	for i, old := range from.Members {
		next := to.Members[i]
		if old.Seat != next.Seat || old.NodeID != next.NodeID || old.SHA256 != next.SHA256 {
			return false
		}
		if old.State == next.State {
			continue
		}
		if to.State == "discarding" || to.State == "discarded" {
			if next.State != "discarded" {
				return false
			}
		} else if !(old.State == "pending" && next.State == "staged" || old.State == "staged" && next.State == "verified") {
			return false
		}
	}
	return true
}

// UpdateHAStage compares all fields under BEGIN IMMEDIATE. Two replies with
// the same timestamp cannot overwrite each other's member progress.
func (s *Store) UpdateHAStage(ctx context.Context, before, after contracts.HAStage) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		saved, r, err := readHAStage(ctx, tx, before.ID)
		if err != nil {
			return err
		}
		if !sameHAStage(before, saved) || !validStageUpdate(saved, after) || !validStage(after, r) {
			return ErrHAConflict
		}
		switch after.State {
		case "staged":
			// A lease may have been acquired much earlier than the attempt.
			// Fence finalization against the sample taken for this attempt,
			// in the same transaction as the terminal success transition.
			var raw string
			if err = tx.QueryRowContext(ctx, `SELECT fresh_report_json FROM ha_stages WHERE id=?`, saved.ID).Scan(&raw); err != nil {
				return err
			}
			r.Report = contracts.HAPreflightReport{}
			if json.Unmarshal([]byte(raw), &r.Report) != nil {
				return ErrHAConflict
			}
			if _, err = checkHAReservationTx(ctx, tx, r); err != nil {
				return err
			}
		case "staging":
			var held bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_claims
 WHERE id=? AND NOT allocated AND created_at_ns=? AND expires_at_ns=? AND expires_at_ns>?)`, r.ID, r.CreatedAt.UnixNano(), r.ExpiresAt.UnixNano(), time.Now().UnixNano()).Scan(&held)
			if err != nil {
				return err
			}
			if !held {
				return ErrNotFound
			}
		}
		members, err := json.Marshal(after.Members)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE ha_stages SET state=?,updated_at_ns=?,members_json=? WHERE id=? AND state=? AND updated_at_ns=?`,
			after.State, after.UpdatedAt.UnixNano(), string(members), before.ID, before.State, before.UpdatedAt.UnixNano())
		return haChanged(res, err)
	})
}

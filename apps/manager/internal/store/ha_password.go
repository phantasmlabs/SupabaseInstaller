package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

type HAPasswordRotation struct {
	HAShutdown
	ServerIdentity        contracts.HAServer
	System, Config, Phase string
	Old, Next             secrets.Envelope
}

func passwordSource(ctx context.Context, tx *sql.Tx, j HAShutdown) (HAPasswordRotation, secrets.Envelope, error) {
	r := HAPasswordRotation{HAShutdown: j}
	var current secrets.Envelope
	var err error
	r.ServerIdentity, _, err = scanHAServer(tx.QueryRowContext(ctx, serverQuery+" WHERE s.id=?", j.Server))
	if err != nil || r.ServerIdentity.State != "prepared" {
		return r, current, ErrHAConflict
	}
	err = tx.QueryRowContext(ctx, `SELECT z.system_id,s.envelope_version,s.nonce,s.ciphertext
 FROM ha_maintenance h JOIN ha_servers s ON s.id=h.server_id
 JOIN ha_dcs d ON d.server_id=s.id AND d.id=h.run_id
 JOIN ha_primaries p ON p.dcs_id=d.id AND p.server_id=s.id AND p.state='running'
 JOIN ha_seeds z ON z.id=p.seed_id AND z.state='initialized' AND z.manifest_sha256=d.manifest_sha256
 WHERE h.server_id=? AND h.id=? AND h.run_id=? AND h.cleanup=0 AND h.shutdown=0 AND d.state='running'
 AND d.manifest_sha256=? AND (SELECT COUNT(*) FROM ha_standbys WHERE primary_id=p.id AND state='running')=2
 AND NOT EXISTS(SELECT 1 FROM ha_writers WHERE primary_id=p.id AND state<>'stopped')
 AND NOT EXISTS(SELECT 1 FROM ha_apps WHERE primary_id=p.id AND state<>'stopped')
 AND NOT EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=p.id AND state<>'stopped')
 AND NOT EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=p.id AND state<>'closed')
 AND NOT EXISTS(SELECT 1 FROM ha_trust_rotations WHERE server_id=s.id AND state<>'removed')`, j.Server, j.Hold, j.Run, r.ServerIdentity.ManifestSHA256).Scan(&r.System, &current.Version, &current.Nonce, &current.Ciphertext)
	if err != nil || !contracts.ValidPGSystemID(r.System) || !validServerEnvelope(current) {
		return r, current, ErrHAConflict
	}
	return r, current, nil
}

func samePasswordEnvelope(a, b secrets.Envelope) bool {
	return a.Version == b.Version && bytes.Equal(a.Nonce, b.Nonce) && bytes.Equal(a.Ciphertext, b.Ciphertext)
}

// BeginHAPassword commits the recoverable intent before any remote changes.
func (s *Store) BeginHAPassword(ctx context.Context, j HAShutdown, config string, rollback bool, generate func(contracts.HAServer, secrets.Envelope) (secrets.Envelope, error)) (HAPasswordRotation, error) {
	var result HAPasswordRotation
	if !nodeidentity.ValidFingerprint(config) {
		return result, ErrHAConflict
	}
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		r, current, e := passwordSource(ctx, tx, j)
		if e != nil {
			return e
		}
		r.Old.Version, r.Next.Version = 1, 1
		e = tx.QueryRowContext(ctx, `SELECT config_sha256,phase,old_nonce,old_cipher,new_nonce,new_cipher FROM ha_password_rotations WHERE server_id=? AND hold_id=? AND run_id=?`, j.Server, j.Hold, j.Run).Scan(&r.Config, &r.Phase, &r.Old.Nonce, &r.Old.Ciphertext, &r.Next.Nonce, &r.Next.Ciphertext)
		if errors.Is(e, sql.ErrNoRows) && !rollback {
			r.Phase, r.Config, r.Old = "applying", config, current
			r.Next, e = generate(r.ServerIdentity, current)
			if e != nil || !validServerEnvelope(r.Next) {
				return ErrHAConflict
			}
			if e := haChanged(tx.ExecContext(ctx, `INSERT INTO ha_password_rotations(server_id,hold_id,run_id,config_sha256,phase,old_nonce,old_cipher,new_nonce,new_cipher)VALUES(?,?,?,?,'applying',?,?,?,?)`, j.Server, j.Hold, j.Run, config, r.Old.Nonce, r.Old.Ciphertext, r.Next.Nonce, r.Next.Ciphertext)); e != nil {
				return e
			}
		} else if e != nil || config != r.Config {
			return ErrHAConflict
		}
		isOld, isNew := samePasswordEnvelope(current, r.Old), samePasswordEnvelope(current, r.Next)
		switch r.Phase {
		case "applied":
			if !isNew {
				return ErrHAConflict
			}
		case "applying", "rolled_back":
			if !isOld {
				return ErrHAConflict
			}
		case "rolling_back":
			if !isOld && !isNew {
				return ErrHAConflict
			}
		default:
			return ErrHAConflict
		}
		if rollback && (r.Phase == "applying" || r.Phase == "applied") {
			if e := haChanged(tx.ExecContext(ctx, "UPDATE ha_password_rotations SET phase='rolling_back' WHERE hold_id=? AND phase=?", j.Hold, r.Phase)); e != nil {
				return e
			}
			r.Phase = "rolling_back"
		}
		if !rollback && (r.Phase == "rolling_back" || r.Phase == "rolled_back") {
			return ErrHAConflict
		}
		result = r
		return nil
	})
	return result, err
}

func (s *Store) FinishHAPassword(ctx context.Context, r HAPasswordRotation) error {
	if r.Phase != "applying" && r.Phase != "rolling_back" {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		check, current, e := passwordSource(ctx, tx, r.HAShutdown)
		if e != nil || r.System != check.System || r.ServerIdentity.ManifestSHA256 != check.ServerIdentity.ManifestSHA256 {
			return ErrHAConflict
		}
		phase, desired := "applied", r.Next
		if r.Phase == "rolling_back" {
			phase, desired = "rolled_back", r.Old
		}
		if !samePasswordEnvelope(current, desired) {
			if e := haChanged(tx.ExecContext(ctx, `UPDATE ha_servers SET nonce=?,ciphertext=? WHERE id=? AND state='prepared' AND nonce=? AND ciphertext=?`, desired.Nonce, desired.Ciphertext, r.Server, current.Nonce, current.Ciphertext)); e != nil {
				return e
			}
		}
		return haChanged(tx.ExecContext(ctx, `UPDATE ha_password_rotations SET phase=? WHERE server_id=? AND hold_id=? AND run_id=? AND phase=? AND config_sha256=? AND old_nonce=? AND old_cipher=? AND new_nonce=? AND new_cipher=?`, phase, r.Server, r.Hold, r.Run, r.Phase, r.Config, r.Old.Nonce, r.Old.Ciphertext, r.Next.Nonce, r.Next.Ciphertext))
	})
}

// RebindHAPassword permits repair of a bad SSH address or a replaced
// container without changing the database identity, direction or key pair.
func (s *Store) RebindHAPassword(ctx context.Context, j HAShutdown, previous, desired string) error {
	if !nodeidentity.ValidFingerprint(previous) || !nodeidentity.ValidFingerprint(desired) || previous == desired {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if _, _, err := passwordSource(ctx, tx, j); err != nil {
			return err
		}
		return haChanged(tx.ExecContext(ctx, `UPDATE ha_password_rotations SET config_sha256=?
 WHERE server_id=? AND hold_id=? AND run_id=? AND config_sha256=? AND phase IN ('applying','rolling_back')`, desired, j.Server, j.Hold, j.Run, previous))
	})
}

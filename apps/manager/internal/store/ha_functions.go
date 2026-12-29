package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

func functionServer(ctx context.Context, tx *sql.Tx, id string) error {
	server, _, err := readHAServer(ctx, tx, id)
	if err != nil {
		return err
	}
	if server.State != "prepared" {
		return ErrHAConflict
	}
	return nil
}

// PutHAFunction stages an encrypted source envelope. A retry may encrypt the same
// source with a fresh nonce, but never replaces the originally accepted bytes.
func (s *Store) PutHAFunction(ctx context.Context, serverID, name, sha string, ciphertext []byte) error {
	_, err := s.StageHAFunction(ctx, serverID, name, sha, ciphertext)
	return err
}

// The version row is the durable upload operation. Its immutable creation time
// distinguishes an explicit delete and re-upload from a network retry.
func uploadOperation(v contracts.HAFunctionVersion) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("ha-upload\x00%s\x00%s\x00%s\x00%d", v.ServerID, v.Name, v.SHA256, v.CreatedAt.UnixNano())))
	return fmt.Sprintf("%x", digest[:16])
}

func (s *Store) StageHAFunction(ctx context.Context, serverID, name, sha string, ciphertext []byte) (contracts.HAFunctionVersion, error) {
	var zero contracts.HAFunctionVersion
	if !contracts.ValidHAFunctionName(name) || !nodeidentity.ValidFingerprint(sha) || len(ciphertext) == 0 || len(ciphertext) > 24<<10 {
		return zero, ErrHAConflict
	}
	v := contracts.HAFunctionVersion{ServerID: serverID, Name: name, SHA256: sha}
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := functionServer(ctx, tx, serverID); err != nil {
			return err
		}
		var created int64
		err := tx.QueryRowContext(ctx, "SELECT active,created_at_ns FROM ha_function_versions WHERE server_id=? AND name=? AND sha256=?", serverID, name, sha).Scan(&v.Active, &created)
		if errors.Is(err, sql.ErrNoRows) {
			created = time.Now().UnixNano()
			result, e := tx.ExecContext(ctx, "INSERT INTO ha_function_versions(server_id,name,sha256,ciphertext,created_at_ns) VALUES(?,?,?,?,?)", serverID, name, sha, ciphertext, created)
			err = haChanged(result, e)
		}
		v.CreatedAt = time.Unix(0, created).UTC()
		return err
	})
	if err != nil {
		return zero, err
	}
	v.OperationID = uploadOperation(v)
	return v, nil
}

func (s *Store) HAFunctionVersions(ctx context.Context, serverID string) ([]contracts.HAFunctionVersion, error) {
	out := []contracts.HAFunctionVersion{}
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if err := functionServer(ctx, tx, serverID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT name,sha256,active,created_at_ns FROM ha_function_versions WHERE server_id=? ORDER BY name,created_at_ns DESC,sha256`, serverID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			v := contracts.HAFunctionVersion{ServerID: serverID}
			var created int64
			if err := rows.Scan(&v.Name, &v.SHA256, &v.Active, &created); err != nil {
				return err
			}
			v.CreatedAt = time.Unix(0, created).UTC()
			v.OperationID = uploadOperation(v)
			out = append(out, v)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) HAFunctionCiphertext(ctx context.Context, serverID, name, sha string) ([]byte, error) {
	var encrypted []byte
	err := s.db.QueryRowContext(ctx, `SELECT f.ciphertext FROM ha_function_versions f JOIN ha_servers s ON s.id=f.server_id WHERE s.id=? AND s.state='prepared' AND f.name=? AND f.sha256=?`, serverID, name, sha).Scan(&encrypted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return encrypted, err
}

// Selection is a compare-and-swap, including rollback to an older digest.
// Both changes roll back if the new version is missing or a pin blocks it.
func (s *Store) SelectHAFunction(ctx context.Context, serverID, name, sha, expected string) error {
	if !contracts.ValidHAFunctionName(name) || sha != "" && !nodeidentity.ValidFingerprint(sha) || expected != "" && !nodeidentity.ValidFingerprint(expected) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := functionServer(ctx, tx, serverID); err != nil {
			return err
		}
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT sha256 FROM ha_function_versions WHERE server_id=? AND name=? AND active=1),'')`, serverID, name).Scan(&current); err != nil {
			return err
		}
		if current != expected {
			return ErrHAConflict
		}
		if sha == current {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM ha_rollout_seats WHERE server_id=?", serverID); err != nil {
			return err
		}
		if current != "" {
			result, err := tx.ExecContext(ctx, `UPDATE ha_function_versions SET active=0 WHERE server_id=? AND name=? AND sha256=? AND active=1`, serverID, name, current)
			if err := haChanged(result, err); err != nil {
				return err
			}
		}
		if sha == "" {
			return nil
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_function_versions WHERE server_id=? AND name=? AND sha256=?)`, serverID, name, sha).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		result, err := tx.ExecContext(ctx, `UPDATE ha_function_versions SET active=1 WHERE server_id=? AND name=? AND sha256=?`, serverID, name, sha)
		return haChanged(result, err)
	})
}

// Compare the exact selected set in the same transaction that pins the application.
func checkHAFunctions(ctx context.Context, tx *sql.Tx, serverID string, selected []contracts.HAFunctionVersion) error {
	rows, err := tx.QueryContext(ctx, `SELECT name,sha256 FROM ha_function_versions WHERE server_id=? AND active=1 ORDER BY name`, serverID)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var name, sha string
		if err := rows.Scan(&name, &sha); err != nil {
			return err
		}
		if i >= len(selected) || selected[i].Name != name || selected[i].SHA256 != sha || selected[i].ServerID != serverID || !selected[i].Active {
			return ErrHAConflict
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i != len(selected) {
		return ErrHAConflict
	}
	return nil
}

// DeleteHAFunction frees one encrypted Manager history slot. Repeating a
// completed delete is harmless. A stale client cannot delete a new selection.
func (s *Store) DeleteHAFunction(ctx context.Context, serverID, name, sha string) error {
	if !contracts.ValidHAFunctionName(name) || !nodeidentity.ValidFingerprint(sha) {
		return ErrHAConflict
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := functionServer(ctx, tx, serverID); err != nil {
			return err
		}
		var active bool
		err := tx.QueryRowContext(ctx, "SELECT active FROM ha_function_versions WHERE server_id=? AND name=? AND sha256=?", serverID, name, sha).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var pinned bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ha_app_releases WHERE server_id=?1 AND name=?2 AND sha256=?3)
 OR EXISTS(SELECT 1 FROM ha_rollout_seats c JOIN ha_primaries p ON p.id=c.primary_id AND p.state='running'
 WHERE c.server_id=?1 AND c.name=?2 AND c.previous=?3 AND
 (c.drained_id<>'' OR EXISTS(SELECT 1 FROM ha_apps a WHERE a.primary_id=p.id AND a.state<>'stopped')))`, serverID, name, sha).Scan(&pinned); err != nil {
			return err
		}
		if active || pinned {
			return ErrHAConflict
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM ha_function_versions WHERE server_id=? AND name=? AND sha256=? AND active=0", serverID, name, sha)
		return haChanged(result, err)
	})
}

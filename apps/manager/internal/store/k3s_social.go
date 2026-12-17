package store

import (
	"context"
	"database/sql"
	"errors"

	"supabase-manager/apps/manager/internal/secrets"
)

// Bind once. Re-using an installation ID with another cluster, project or token
// must not expose an existing project's encrypted OAuth credentials.
func (s *Store) BindK3sSocial(ctx context.Context, id string, fingerprint []byte) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO k3s_social_bindings(id,fingerprint) VALUES(?,?) ON CONFLICT(id) DO NOTHING", id, fingerprint)
	if err != nil {
		return err
	}
	if !s.K3sSocialReady(ctx, id, fingerprint) {
		return errors.New("K3s login installation changed")
	}
	return nil
}

func (s *Store) K3sSocialReady(ctx context.Context, id string, fingerprint []byte) bool {
	var bound bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM k3s_social_bindings WHERE id=? AND fingerprint=?)", id, fingerprint).Scan(&bound)
	return err == nil && bound
}

func (s *Store) K3sSocialLogin(ctx context.Context, id, kind string) (secrets.Envelope, error) {
	var e secrets.Envelope
	err := s.db.QueryRowContext(ctx, "SELECT envelope_version,nonce,ciphertext FROM k3s_social_login WHERE project_id=? AND provider=?", id, kind).Scan(&e.Version, &e.Nonce, &e.Ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return e, err
}

func (s *Store) SaveK3sSocialLogin(ctx context.Context, id, kind string, e secrets.Envelope) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO k3s_social_login(project_id,provider,envelope_version,nonce,ciphertext) VALUES(?,?,?,?,?)
    ON CONFLICT(project_id,provider) DO UPDATE SET envelope_version=excluded.envelope_version,nonce=excluded.nonce,ciphertext=excluded.ciphertext`,
		id, kind, e.Version, e.Nonce, e.Ciphertext)
	return err
}

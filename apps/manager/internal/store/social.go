package store

import (
	"context"
	"database/sql"
	"errors"

	"supabase-manager/apps/manager/internal/secrets"
)

func (s *Store) SocialLogin(ctx context.Context, id, provider string) (secrets.Envelope, error) {
	var e secrets.Envelope
	err := s.db.QueryRowContext(ctx, "SELECT envelope_version,nonce,ciphertext FROM social_login WHERE project_id=? AND provider=?", id, provider).Scan(&e.Version, &e.Nonce, &e.Ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return e, err
}

func (s *Store) SaveSocialLogin(ctx context.Context, id, provider string, e secrets.Envelope) error {
	return s.inTargetTx(ctx, id, func(tx *sql.Tx) error {
		return saveSocialLogin(ctx, tx, id, provider, e)
	})
}
func saveSocialLogin(ctx context.Context, tx *sql.Tx, id, provider string, e secrets.Envelope) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO social_login(project_id,provider,envelope_version,nonce,ciphertext)
 VALUES(?,?,?,?,?) ON CONFLICT(project_id,provider) DO UPDATE SET envelope_version=excluded.envelope_version,nonce=excluded.nonce,ciphertext=excluded.ciphertext`, id, provider, e.Version, e.Nonce, e.Ciphertext)
	return err
}

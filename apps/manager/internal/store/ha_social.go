package store

import (
	"context"
	"database/sql"
	"errors"

	"supabase-manager/apps/manager/internal/secrets"
)

// Only the immutable server selected by the operator may serve this origin.
// Maintenance and retirement fence both new and in-flight authorization.
func (s *Store) HASocialReady(ctx context.Context, id, api, site, egress string) bool {
	var ready bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM ha_servers s JOIN ha_primaries p ON p.server_id=s.id
 JOIN ha_apps a ON a.primary_id=p.id JOIN ha_auth_origins o ON o.app_id=a.id
 WHERE s.id=? AND s.state='prepared' AND s.active_id=s.id AND p.state='running'
 AND a.state='running' AND a.auth_count>0 AND o.api='https://'||s.http_host AND o.api=? AND o.site=? AND o.egress=?
 AND NOT EXISTS(SELECT 1 FROM ha_maintenance m WHERE m.server_id=s.id)
 AND EXISTS(SELECT 1 FROM ha_gateways g WHERE g.primary_id=p.id AND g.state='running'))`, id, api, site, egress).Scan(&ready)
	return err == nil && ready
}

func (s *Store) HASocialLogin(ctx context.Context, id, kind string) (secrets.Envelope, error) {
	var e secrets.Envelope
	err := s.db.QueryRowContext(ctx, `SELECT c.envelope_version,c.nonce,c.ciphertext FROM ha_social_login c JOIN ha_servers s ON s.id=c.server_id
 WHERE c.server_id=? AND c.provider=? AND s.state='prepared'`, id, kind).Scan(&e.Version, &e.Nonce, &e.Ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return e, err
}
func (s *Store) SaveHASocialLogin(ctx context.Context, id, kind string, e secrets.Envelope) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := allowHAStart(ctx, tx, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO ha_social_login(server_id,provider,envelope_version,nonce,ciphertext)
 SELECT id,?,?,?,? FROM ha_servers WHERE id=? AND state='prepared' AND active_id=id
 ON CONFLICT(server_id,provider) DO UPDATE SET envelope_version=excluded.envelope_version,nonce=excluded.nonce,ciphertext=excluded.ciphertext`, kind, e.Version, e.Nonce, e.Ciphertext, id)
		return haChanged(res, err)
	})
}

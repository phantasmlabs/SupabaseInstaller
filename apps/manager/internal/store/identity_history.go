package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

type SecretLookup func(context.Context, string, string) (secrets.Envelope, error)

// Hold the same BEGIN IMMEDIATE barrier as configuration admission only on
// the exceptional recovery path. Read secrets inside it, never via a second
// connection. A later successful reconcile must supersede the old rotation.
func (s *Store) WithIdentityHistory(ctx context.Context, p contracts.Project, fn func(contracts.IdentityHistory, contracts.ProjectConfiguration, SecretLookup) error) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		target, err := resolveTarget(ctx, tx, p.ID, "")
		if err != nil || target.Slug != p.Slug || target.Deployment != p.Deployment || p.Deployment.ValidateLocal() != nil {
			return contracts.ErrBackupInvalid
		}
		if _, deleting := s.deleting.Load(p.ID); deleting {
			return ErrConfigurationBusy
		}
		var busy bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE project_id=? AND status IN ('RUNNING','QUEUED','ROLLING_BACK')) OR EXISTS(SELECT 1 FROM project_configuration_leases WHERE project_id=?)`, p.ID, p.ID).Scan(&busy)
		if err != nil {
			return err
		}
		if busy {
			return ErrConfigurationBusy
		}
		var h contracts.IdentityHistory
		var raw string
		err = tx.QueryRowContext(ctx, `SELECT c.operation_id,c.config_json FROM projects p
        JOIN project_configuration pc ON pc.project_id=p.id
        JOIN operation_configurations c ON c.project_id=p.id AND c.revision=p.config_revision
        JOIN operations o ON o.id=c.operation_id AND o.project_id=p.id
        WHERE p.id=? AND p.config_revision=? AND p.last_good_revision=p.config_revision
        AND p.status IN ('RUNNING','DEGRADED') AND json_extract(p.services_json,'$.database')=1
        AND o.type='UPDATE_CONFIG' AND o.status='SUCCEEDED' AND julianday(o.finished_at)>=julianday(o.created_at)
        AND c.operation_kind IN ('SYNC_OFFICIAL_RUNTIME','UPDATE_CONFIG')
        AND c.config_json=pc.config_json
        AND NOT EXISTS(SELECT 1 FROM operation_configurations other JOIN operations x ON x.id=other.operation_id
          WHERE other.project_id=p.id AND x.status='SUCCEEDED' AND other.revision>=c.revision AND other.operation_id<>c.operation_id)`, p.ID, p.ConfigurationRevision).Scan(&h.Applied, &raw)
		var cfg contracts.ProjectConfiguration
		if err != nil || json.Unmarshal([]byte(raw), &cfg) != nil || !cfg.Services.Database || cfg.Revision != p.ConfigurationRevision {
			return contracts.ErrBackupInvalid
		}
		err = tx.QueryRowContext(ctx, `SELECT c.operation_id,c.revision FROM operation_configurations c JOIN operations o ON o.id=c.operation_id AND o.project_id=c.project_id
        WHERE c.project_id=? AND o.type='UPDATE_CONFIG' AND c.operation_kind='ROTATE_DATABASE_PASSWORD'
        AND o.status='ROLLED_BACK' AND julianday(o.finished_at) < (SELECT julianday(created_at) FROM operations WHERE id=?)
        AND c.revision<? ORDER BY o.finished_at DESC LIMIT 1`, p.ID, h.Applied, p.ConfigurationRevision).Scan(&h.Rotation, &h.RotationRevision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, id := range []string{h.Applied, h.Rotation} {
			if id == "" {
				continue
			}
			bound, e := resolveTarget(ctx, tx, p.ID, id)
			if e != nil || bound != target {
				return contracts.ErrBackupInvalid
			}
		}
		return fn(h, cfg, func(ctx context.Context, id, kind string) (secrets.Envelope, error) {
			return getSecret(ctx, tx, id, kind)
		})
	})
}

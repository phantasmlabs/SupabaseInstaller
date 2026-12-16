package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
)

type HABackupPolicy struct {
	ServerID string `json:"serverId"`
	SystemID string `json:"systemId"`
	Revision int64  `json:"revision"`
	Enabled  bool   `json:"enabled"`
	TimeUTC  string `json:"timeUTC"`
}

func (p HABackupPolicy) Valid() bool {
	clock, err := time.Parse("15:04", p.TimeUTC)
	return err == nil && clock.Format("15:04") == p.TimeUTC && contracts.ValidPGSystemID(p.SystemID) && p.Revision >= 0 && p.Revision <= 9007199254740991
}

// Check identity, maintenance, switch and revision together with the update.
// A policy must not silently follow a replacement database or a reused slug.
const haPolicySource = ` FROM ha_servers s
 JOIN ha_primaries r ON r.server_id=s.id AND r.state='running'
 JOIN ha_seeds p ON p.server_id=s.id AND p.id=r.seed_id AND p.state='initialized'
 LEFT JOIN ha_backup_policies b ON b.server_id=s.id
 WHERE s.id=? AND s.state='prepared' AND (b.server_id IS NULL OR b.system_id=p.system_id)
 AND NOT EXISTS(SELECT 1 FROM ha_maintenance WHERE server_id=s.id)
 AND NOT EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=r.id AND state='switching')`

func (s *Store) HABackupPolicy(ctx context.Context, server string) (HABackupPolicy, error) {
	var p HABackupPolicy
	err := s.db.QueryRowContext(ctx, `SELECT s.id,p.system_id,COALESCE(b.revision,0),COALESCE(b.enabled,0),COALESCE(b.time_utc,'02:00')`+haPolicySource, server).Scan(&p.ServerID, &p.SystemID, &p.Revision, &p.Enabled, &p.TimeUTC)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !p.Valid()) {
		return HABackupPolicy{}, ErrHAConflict
	}
	return p, err
}

func (s *Store) SaveHABackupPolicy(ctx context.Context, p HABackupPolicy) error {
	if !p.Valid() || p.Revision == 9007199254740991 {
		return ErrHAConflict
	}
	return haChanged(s.db.ExecContext(ctx, `INSERT INTO ha_backup_policies(server_id,system_id,revision,enabled,time_utc)
 SELECT s.id,p.system_id,COALESCE(b.revision,0)+1,?,?`+haPolicySource+`
 AND p.system_id=? AND COALESCE(b.revision,0)=?
 ON CONFLICT(server_id) DO UPDATE SET revision=excluded.revision,enabled=excluded.enabled,time_utc=excluded.time_utc`,
		p.Enabled, p.TimeUTC, p.ServerID, p.SystemID, p.Revision))
}

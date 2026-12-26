package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"supabase-manager/internal/contracts"
)

var ErrBackupBusy = errors.New("database backup in progress")
var ErrBackupSource = errors.New("a running local database with applied configuration is required")
var ErrBackupStorageBackend = errors.New("local recovery points require local file storage")
var ErrBackupStorageDisabled = errors.New("storage coordination requires enabled local Storage")

// BackupOptions contains only choices an administrator can make. The store
// binds them to the project, revision and operation in the same transaction.
type BackupOptions struct {
	Scope             string
	CoordinateStorage bool
}

func (o BackupOptions) Valid() bool {
	return o.Scope == contracts.BackupScopeLocal || (o.Scope == "" && !o.CoordinateStorage)
}

type BackupJob struct {
	OperationID       string                    `json:"operationId"`
	Scope             string                    `json:"scope,omitempty"`
	CoordinateStorage bool                      `json:"coordinateStorage,omitempty"`
	Status            contracts.OperationStatus `json:"status"`
	CreatedAt         time.Time                 `json:"createdAt"`
	FinishedAt        *time.Time                `json:"finishedAt,omitempty"`
	Failure           string                    `json:"failure,omitempty"`
	Backup            *contracts.DatabaseBackup `json:"backup,omitempty"`
}

func checkBackupIdle(ctx context.Context, db rowQuerier, projectID string) error {
	var busy bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE project_id=? AND type='BACKUP' AND status IN ('QUEUED','RUNNING'))`, projectID).Scan(&busy)
	if err != nil {
		return err
	}
	if busy {
		return ErrBackupBusy
	}
	return nil
}

// ForceDelete executes synchronously without an operations row. Reserve the
// project against backup admission until both runtime and metadata are done.
func (s *Store) BeginInlineDelete(ctx context.Context, projectID string) (func(), error) {
	if _, loaded := s.deleting.LoadOrStore(projectID, true); loaded {
		return nil, ErrConfigurationBusy
	}
	unlock := func() { s.deleting.Delete(projectID) }
	if err := checkBackupIdle(ctx, s.db, projectID); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func (s *Store) AdmitBackup(ctx context.Context, op contracts.Operation) (string, error) {
	return s.AdmitBackupWithScope(ctx, op, "")
}

// The applied configuration selects the backend. A storage directory and
// an S3-compatible API can both exist with an external backend.
func localBackupSource(ctx context.Context, db rowQuerier, projectID string, requireStorage bool) (bool, error) {
	var backend sql.NullString
	var enabled bool
	err := db.QueryRowContext(ctx, `SELECT json_extract(c.config_json,'$.storage.backend'),
 json_type(c.config_json,'$.services.storage') IS 'true'
 FROM projects p JOIN project_configuration c ON c.project_id=p.id
 WHERE p.id=? AND p.config_revision=p.last_good_revision`, projectID).Scan(&backend, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrBackupSource
	}
	if err != nil {
		return false, err
	}
	if !backend.Valid || (backend.String != "" && backend.String != string(contracts.StorageBackendLocal)) {
		return false, ErrBackupStorageBackend
	}
	if requireStorage && !enabled {
		return false, ErrBackupStorageDisabled
	}
	return enabled, nil
}

func (s *Store) LocalBackupSource(ctx context.Context, projectID string) error {
	_, err := s.CheckLocalBackupSource(ctx, projectID, false)
	return err
}

func (s *Store) CheckLocalBackupSource(ctx context.Context, projectID string, requireStorage bool) (storageEnabled bool, err error) {
	return localBackupSource(ctx, s.db, projectID, requireStorage)
}

func (s *Store) AdmitBackupWithScope(ctx context.Context, op contracts.Operation, scope string) (string, error) {
	return s.AdmitBackupWithOptions(ctx, op, BackupOptions{Scope: scope})
}

func (s *Store) AdmitBackupWithOptions(ctx context.Context, op contracts.Operation, options BackupOptions) (string, error) {
	return s.admitBackup(ctx, op, options, nil)
}

// AdmitScheduledBackup cannot request file capture or Storage coordination.
// A manual backup may have started and finished during the repository probe.
func (s *Store) AdmitScheduledBackup(ctx context.Context, op contracts.Operation, previousID string) (string, error) {
	return s.admitBackup(ctx, op, BackupOptions{}, &previousID)
}

func authorizedBackupTarget(ctx context.Context, t Target) bool {
	bound, ok := boundTarget(ctx)
	return t.Deployment.ValidateLocal() == nil || (ok && bound == t && t.Deployment.Generation == 1 && t.NodeGeneration > 0)
}

func (s *Store) admitBackup(ctx context.Context, op contracts.Operation, options BackupOptions, scheduledAfter *string) (string, error) {
	if !options.Valid() {
		return "", contracts.ErrBackupInvalid
	}
	id := op.ID
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTarget(ctx, tx, op.ProjectID, "")
		if err != nil {
			return err
		}
		if !authorizedBackupTarget(ctx, t) || op.Type != contracts.OperationBackup || op.Status != contracts.OperationQueued || !contracts.ValidBackupID(op.ID) {
			return contracts.ErrDeploymentUnavailable
		}
		if _, busy := s.deleting.Load(op.ProjectID); busy {
			return ErrConfigurationBusy
		}
		if scheduledAfter != nil {
			var previous string
			var active bool
			err = tx.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT operation_id FROM database_backups WHERE project_id=? AND scope='' ORDER BY rowid DESC LIMIT 1),''),
 EXISTS(SELECT 1 FROM operations WHERE type='BACKUP' AND status IN ('QUEUED','RUNNING','ROLLING_BACK'))`, op.ProjectID).Scan(&previous, &active)
			if err != nil {
				return err
			}
			if previous != *scheduledAfter || active {
				return ErrBackupBusy
			}
		}
		var active, kind string
		var activeScope sql.NullString
		var activeCoordination sql.NullBool
		err = tx.QueryRowContext(ctx, `SELECT o.id,o.type,b.scope,b.coordinate_storage FROM operations o
 LEFT JOIN database_backups b ON b.operation_id=o.id AND b.project_id=o.project_id
 WHERE o.project_id=? AND o.status IN ('QUEUED','RUNNING','ROLLING_BACK') LIMIT 1`, op.ProjectID).Scan(&active, &kind, &activeScope, &activeCoordination)
		if err == nil {
			if kind != "BACKUP" || !activeScope.Valid || activeScope.String != options.Scope ||
				!activeCoordination.Valid || activeCoordination.Bool != options.CoordinateStorage {
				return ErrConfigurationBusy
			}
			if _, err = resolveTarget(ctx, tx, op.ProjectID, active); err != nil {
				return err
			}
			id = active
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if options.Scope == contracts.BackupScopeLocal {
			if _, err := localBackupSource(ctx, tx, op.ProjectID, options.CoordinateStorage); err != nil {
				return err
			}
		}
		var revision int64
		err = tx.QueryRowContext(ctx, `SELECT config_revision FROM projects WHERE id=? AND status='RUNNING' AND config_revision=last_good_revision AND json_extract(services_json,'$.database')=1`, op.ProjectID).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBackupSource
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO operations(id,project_id,type,status,progress,created_at) VALUES(?,?,'BACKUP','QUEUED',0,?)`, id, op.ProjectID, formatTime(op.CreatedAt)); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO database_backups(operation_id,project_id,slug,revision,scope,coordinate_storage,created_at)
 VALUES(?,?,?,?,?,?,?)`, id, op.ProjectID, t.Slug, revision, options.Scope, options.CoordinateStorage, formatTime(op.CreatedAt)); err != nil {
			return err
		}
		return appendOperationEvent(ctx, tx, id, "OPERATION_QUEUED", json.RawMessage(`{"status":"QUEUED"}`), op.CreatedAt)
	})
	return id, err
}

func (s *Store) BackupRequest(ctx context.Context, op contracts.Operation) (contracts.DatabaseBackupRequest, error) {
	var req contracts.DatabaseBackupRequest
	err := s.db.QueryRowContext(ctx, `SELECT operation_id,project_id,slug,revision,scope,coordinate_storage
 FROM database_backups WHERE operation_id=? AND project_id=?`, op.ID, op.ProjectID).
		Scan(&req.BackupID, &req.ProjectID, &req.Slug, &req.Revision, &req.Scope, &req.CoordinateStorage)
	return req, err
}

func (s *Store) StartBackup(ctx context.Context, req contracts.DatabaseBackupRequest, now time.Time) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		if err := checkBoundTarget(ctx, tx, req.ProjectID, req.BackupID); err != nil {
			return err
		}
		step := "DATABASE_BASE_BACKUP"
		if req.Scope == contracts.BackupScopeLocal {
			step = "LOCAL_RECOVERY_POINT"
		}
		result, err := tx.ExecContext(ctx, `UPDATE operations SET status='RUNNING',started_at=?,progress=10,current_step=?
   WHERE id=? AND project_id=? AND type='BACKUP' AND status='QUEUED'
   AND EXISTS(SELECT 1 FROM database_backups b WHERE b.operation_id=operations.id AND b.project_id=operations.project_id
              AND b.slug=? AND b.revision=? AND b.scope=? AND b.coordinate_storage=?)`,
			formatTime(now), step, req.BackupID, req.ProjectID, req.Slug, req.Revision, req.Scope, req.CoordinateStorage)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return ErrBackupBusy
		}
		return appendOperationEvent(ctx, tx, req.BackupID, "OPERATION_STARTED", json.RawMessage(`{"status":"RUNNING","progress":10}`), now)
	})
}

func (s *Store) PublishBackup(ctx context.Context, req contracts.DatabaseBackupRequest, b contracts.DatabaseBackup, now time.Time) error {
	if err := b.Validate(req); err != nil {
		return err
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		t, err := resolveTarget(ctx, tx, req.ProjectID, req.BackupID)
		if err != nil {
			return err
		}
		if t.Slug != req.Slug || !authorizedBackupTarget(ctx, t) {
			return contracts.ErrDeploymentUnavailable
		}
		result, err := tx.ExecContext(ctx, `UPDATE database_backups SET manifest_json=?
 WHERE operation_id=? AND project_id=? AND slug=? AND revision=? AND scope=? AND coordinate_storage=? AND manifest_json IS NULL`,
			string(data), req.BackupID, req.ProjectID, req.Slug, req.Revision, req.Scope, req.CoordinateStorage)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return contracts.ErrBackupInvalid
		}
		step := "VERIFIED_DATABASE_BACKUP"
		if req.Scope == contracts.BackupScopeLocal {
			step = "VERIFIED_LOCAL_RECOVERY_POINT"
		}
		result, err = tx.ExecContext(ctx, `UPDATE operations SET status='SUCCEEDED',current_step=?,finished_at=?,progress=100 WHERE id=? AND type='BACKUP' AND status='RUNNING'`, step, formatTime(now), req.BackupID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return ErrBackupBusy
		}
		return appendOperationEvent(ctx, tx, req.BackupID, "OPERATION_SUCCEEDED", json.RawMessage(`{"status":"SUCCEEDED","progress":100}`), now)
	})
}

func (s *Store) BackupHistory(ctx context.Context, id string) ([]BackupJob, error) {
	return s.backupHistory(ctx, id, false)
}

// DatabaseBackupTiming returns the latest database-only attempt per status
// in admission order. Recovery points and the UI's 50-row history window
// cannot hide a previous verified base backup or reset its schedule.
func (s *Store) DatabaseBackupTiming(ctx context.Context, id string) ([]BackupJob, error) {
	return s.backupHistory(ctx, id, true)
}

func (s *Store) backupHistory(ctx context.Context, id string, timing bool) ([]BackupJob, error) {
	query := `SELECT b.operation_id,b.scope,b.coordinate_storage,b.slug,b.revision,o.status,b.created_at,o.finished_at,COALESCE(o.error_message,''),b.manifest_json
 FROM database_backups b JOIN operations o ON o.id=b.operation_id WHERE b.project_id=?1`
	if timing {
		query += ` AND b.rowid IN (
 SELECT max(a.rowid) FROM database_backups a JOIN operations active ON active.id=a.operation_id
 WHERE a.project_id=?1 AND a.scope='' GROUP BY active.status) ORDER BY b.rowid DESC`
	} else {
		query += " ORDER BY b.created_at DESC,b.rowid DESC LIMIT 50"
	}
	rows, err := s.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []BackupJob{}
	for rows.Next() {
		var j BackupJob
		var at, slug string
		var revision int64
		var finished, manifest sql.NullString
		if err = rows.Scan(&j.OperationID, &j.Scope, &j.CoordinateStorage, &slug, &revision, &j.Status, &at, &finished, &j.Failure, &manifest); err != nil {
			return nil, err
		}
		if j.CreatedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		if finished.Valid {
			ts, err := time.Parse(time.RFC3339Nano, finished.String)
			if err != nil {
				return nil, err
			}
			j.FinishedAt = &ts
		}
		if manifest.Valid {
			var b contracts.DatabaseBackup
			req := contracts.DatabaseBackupRequest{BackupID: j.OperationID, ProjectID: id, Slug: slug, Revision: revision, Scope: j.Scope, CoordinateStorage: j.CoordinateStorage}
			if json.Unmarshal([]byte(manifest.String), &b) != nil || b.Validate(req) != nil {
				return nil, contracts.ErrBackupInvalid
			}
			j.Backup = &b
		}
		items = append(items, j)
	}
	return items, rows.Err()
}

func (s *Store) BackupIdentityReady(ctx context.Context, p contracts.Project) (bool, error) {
	return s.identityReady(ctx, p, false)
}

// InstallerIdentityReady admits an explicitly stopped *local* project only
// for offline inspection. Registration and migration retain the live gate.
func (s *Store) InstallerIdentityReady(ctx context.Context, p contracts.Project) (bool, error) {
	if p.Deployment.ValidateLocal() != nil || (p.Status != contracts.ProjectStatusRunning &&
		(p.Status != contracts.ProjectStatusStopped || p.Health != contracts.HealthStopped)) {
		return false, nil
	}
	return s.identityReady(ctx, p, true)
}

func (s *Store) identityReady(ctx context.Context, p contracts.Project, inspecting bool) (bool, error) {
	if p.Deployment.Mode != contracts.DeploymentModeStandalone || p.Deployment.Generation != 1 {
		return false, contracts.ErrDeploymentUnavailable
	}
	if _, deleting := s.deleting.Load(p.ID); deleting {
		return false, nil
	}
	var ready bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects p
 WHERE p.id=? AND p.slug=? AND p.config_revision=? AND p.last_good_revision=p.config_revision
 AND ((NOT ? AND p.status IN ('RUNNING','DEGRADED')) OR
      (? AND p.status=? AND p.health=? AND (p.status='RUNNING' OR (p.status='STOPPED' AND p.health='STOPPED'))))
 AND json_extract(p.services_json,'$.database')=1
 AND NOT EXISTS(SELECT 1 FROM operations o WHERE o.project_id=p.id AND o.status IN ('RUNNING','QUEUED','ROLLING_BACK'))
 AND NOT EXISTS(SELECT 1 FROM project_configuration_leases WHERE project_id=p.id))`, p.ID, p.Slug, p.ConfigurationRevision,
		inspecting, inspecting, p.Status, p.Health).Scan(&ready)
	if err != nil || !ready {
		return false, err
	}
	current, err := s.ResolveTarget(ctx, p.ID, "")
	return current.Slug == p.Slug && current.Deployment == p.Deployment && authorizedBackupTarget(ctx, current), err
}

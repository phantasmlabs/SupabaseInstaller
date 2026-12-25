package runtime

import (
	"context"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/internal/contracts"
)

// A backup shares the project's exclusive maintenance lock. It may run
// alongside application writes, never through a reconfigure or deletion.
func (b *Backend) DatabaseBackup(ctx context.Context, repo *dbbackup.Repository, req contracts.DatabaseBackupRequest, recoverOnly bool) (contracts.DatabaseBackup, error) {
	var empty contracts.DatabaseBackup
	if !req.Valid() || repo == nil {
		return empty, contracts.ErrBackupInvalid
	}
	lock, err := b.workspaceLock(req.Slug)
	if err != nil || !lock.TryLock() {
		return empty, dbbackup.ErrBusy
	}
	defer lock.Unlock()
	if recoverOnly {
		return repo.Create(ctx, req, "", "", true)
	}
	if err := b.projectFS.CheckReconcileProjectPath(req.Slug); err != nil {
		return empty, dbbackup.ErrSource
	}
	meta, err := b.projectFS.Metadata(req.Slug)
	if err != nil || meta.Slug != req.Slug || meta.ProjectID != req.ProjectID || meta.Revision != req.Revision || meta.Rotation != nil || !meta.Configuration.Services.Database {
		return empty, dbbackup.ErrSource
	}
	if req.CoordinateStorage && !meta.Configuration.Services.Storage {
		return empty, dbbackup.ErrCoordination
	}
	ref, err := b.projectFS.CurrentRuntimeGeneration(req.Slug)
	if err != nil {
		return empty, dbbackup.ErrSource
	}
	return repo.Create(ctx, req, ref.ProjectDir, meta.TemplateSHA256, false)
}

func (b *Backend) MigrateBackupIdentity(ctx context.Context, req contracts.BackupIdentityMigration) error {
	runner, ok := b.runner.(dbbackup.IdentityRunner)
	if !ok || !req.Valid() {
		return dbbackup.ErrVerification
	}
	lock, err := b.workspaceLock(req.Slug)
	if err != nil {
		return dbbackup.ErrVerification
	}
	if !lock.TryLock() {
		return dbbackup.ErrBusy
	}
	defer lock.Unlock()
	return dbbackup.MigrateLiveIdentity(ctx, b.projectFS, runner, req)
}

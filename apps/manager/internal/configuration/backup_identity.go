package configuration

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"supabase-manager/apps/manager/internal/deployment"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/internal/contracts"
)

type identityMigrator interface {
	MigrateBackupIdentity(context.Context, contracts.BackupIdentityMigration) error
}

// RunBackupIdentityUpgrade checks each installed standalone project once per Manager
// startup. Stopped and busy projects stay pending. A conflict is terminal for
// this project, and never causes a reconcile, a restart or a key replacement.
func (o *Orchestrator) RunBackupIdentityUpgrade(ctx context.Context, client identityMigrator) {
	completed := map[string]bool{}
	for ctx.Err() == nil {
		projects, err := o.store.ListProjects(ctx)
		pending := err != nil
		if err != nil {
			slog.Warn("backup identity scan unavailable")
		}
		for _, p := range projects {
			if ctx.Err() != nil {
				return
			}
			if completed[p.ID] || p.Deployment.Mode != contracts.DeploymentModeStandalone || p.Deployment.Generation != 1 || !p.Services.Database {
				continue
			}
			local := p.Deployment.ValidateLocal() == nil
			if local && o.Nodes != nil || !local && o.Nodes == nil {
				continue
			}
			switch p.Status {
			case contracts.ProjectStatusStopped, contracts.ProjectStatusInstalling:
				pending = true
				continue
			case contracts.ProjectStatusRunning, contracts.ProjectStatusDegraded:
			default:
				continue
			}
			attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := o.migrateBackupIdentity(attempt, client, p)
			cancel()
			if ctx.Err() != nil {
				return
			}
			var failure *provisioner.ClientError
			switch {
			case err == nil:
				completed[p.ID] = true
				slog.Info("database backup identity verified", "project_id", p.ID)
			case errors.Is(err, contracts.ErrBackupInvalid) || errors.As(err, &failure) && (failure.Status == 409 || failure.Status == 400):
				completed[p.ID] = true
				slog.Error("backup identity migration stopped; verify Manager keys, runtime generation and database ownership", "project_id", p.ID)
			default:
				pending = true
				slog.Warn("backup identity migration deferred", "project_id", p.ID)
			}
		}
		if !pending {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

var errMigrationPending = errors.New("project is not ready for identity migration")

func (o *Orchestrator) migrateBackupIdentity(ctx context.Context, client identityMigrator, p contracts.Project) error {
	physical := p.Slug
	if p.Deployment.ValidateLocal() != nil {
		var route deployment.Binding
		var err error
		ctx, route, err = deployment.Project(ctx, o.store, o.Nodes, p, nil)
		if err != nil || route.Client == nil {
			return errMigrationPending
		}
		installed, err := o.store.NodeRuntimeInitialized(ctx, route.Target)
		if err != nil || !installed {
			return errMigrationPending
		}
		client = route.Client
		physical = contracts.RemoteProjectSlug(route.Target.Deployment.NodeID, p.ID, p.Slug)
	}
	snapshot, err := o.store.GetConfiguration(ctx, p.ID)
	if err != nil || snapshot.Revision != p.ConfigurationRevision || snapshot.LastGoodRevision != snapshot.Revision || !snapshot.Configuration.Services.Database {
		return errMigrationPending
	}
	keys, _, err := o.hydrateKinds(ctx, p.ID, identitySecretKinds())
	if err != nil {
		return contracts.ErrBackupInvalid
	}
	// Sign the physical identity. The Agent derives it again from the pinned
	// node and locked logical claim, never from a caller-supplied path.
	req := contracts.NewBackupIdentityMigration(p.ID, physical, p.ConfigurationRevision, keys)
	req.Slug = p.Slug
	if !req.Valid() {
		return contracts.ErrBackupInvalid
	}
	// Re-check admission after decryption. The Provisioner also fences the
	// selected generation against concurrent runtime operations.
	ready, err := o.store.BackupIdentityReady(ctx, p)
	if err != nil || !ready {
		return errMigrationPending
	}
	return client.MigrateBackupIdentity(ctx, req)
}

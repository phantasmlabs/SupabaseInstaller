package configuration

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"supabase-manager/apps/manager/internal/deployment"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/dotenv"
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

// InstallerProof is never a migration authorization. A stopped project must
// still pass the independent cold database check before a switch.
func (o *Orchestrator) InstallerProof(ctx context.Context, p contracts.Project) (string, error) {
	return o.inspectInstallerCredentials(ctx, p, false)
}

// VerifyPreservedCredentials can only return an error or success. It never
// grants a runtime proof. Both original service ledgers must be sealed by
// the caller, including a legacy Storage flag that was never reconciled.
func (o *Orchestrator) VerifyPreservedCredentials(ctx context.Context, p contracts.Project) error {
	if p.Status != contracts.ProjectStatusStopped || p.Health != contracts.HealthStopped {
		return contracts.ErrBackupInvalid
	}
	_, err := o.inspectInstallerCredentials(ctx, p, true)
	return err
}

func (o *Orchestrator) inspectInstallerCredentials(ctx context.Context, p contracts.Project, preserved bool) (string, error) {
	if p.Deployment.ValidateLocal() != nil || !p.Services.Database {
		return "", errMigrationPending
	}
	ready, err := o.store.InstallerIdentityReady(ctx, p)
	if err != nil || !ready {
		return "", errMigrationPending
	}
	s, err := o.store.GetConfiguration(ctx, p.ID)
	if err != nil || s.Revision != p.ConfigurationRevision || s.LastGoodRevision != s.Revision {
		return "", contracts.ErrBackupInvalid
	}
	deployed := p.Services
	if preserved {
		// Compare all other flags. Do not edit either ledger or send a
		// substitute configuration to a worker.
		deployed.Storage = s.Configuration.Services.Storage
	}
	if s.Configuration.Services != deployed {
		return "", contracts.ErrBackupInvalid
	}
	kinds := identitySecretKinds()
	for _, v := range s.Configuration.Functions.Variables {
		if v.ValueSet {
			kinds = append(kinds, "functions."+v.Name)
		}
	}
	keys, vars, err := o.hydrateKinds(ctx, p.ID, kinds)
	if err != nil {
		return "", contracts.ErrBackupInvalid
	}
	values := map[string]string{}
	for _, v := range s.Configuration.Functions.Variables {
		if v.ValueSet {
			value, ok := vars["functions."+v.Name]
			if _, dup := values[v.Name]; !ok || dup {
				return "", contracts.ErrBackupInvalid
			}
			values[v.Name] = value
		}
	}
	proof := contracts.InstallerProof(p.ID, p.Slug, s.Revision, keys, s.Configuration, []byte(dotenv.Render("", values)))
	if proof == "" {
		return "", contracts.ErrBackupInvalid
	}
	if preserved {
		// Run the same credential and secret-marker checks. Discard the
		// result so there is no value a Provisioner could accept.
		return "", nil
	}
	return proof, nil
}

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
	err = client.MigrateBackupIdentity(ctx, req)
	var failure *provisioner.ClientError
	if !errors.As(err, &failure) || failure.Status != 412 || failure.Code != "IDENTITY_HISTORY_REQUIRED" {
		return err
	}
	if p.Deployment.ValidateLocal() != nil {
		return contracts.ErrBackupInvalid
	}
	return o.store.WithIdentityHistory(ctx, p, func(h contracts.IdentityHistory, cfg contracts.ProjectConfiguration, lookup store.SecretLookup) error {
		kinds := identitySecretKinds()
		for _, v := range cfg.Functions.Variables {
			if v.ValueSet {
				kinds = append(kinds, "functions."+v.Name)
			}
		}
		current, vars, e := o.hydrateFrom(ctx, p.ID, kinds, lookup)
		if e != nil || contracts.NewBackupIdentityMigration(p.ID, physical, req.Revision, current) != req {
			return contracts.ErrBackupInvalid
		}
		values := map[string]string{}
		for _, v := range cfg.Functions.Variables {
			if !v.ValueSet {
				continue
			}
			value, ok := vars["functions."+v.Name]
			if _, dup := values[v.Name]; !ok || dup {
				return contracts.ErrBackupInvalid
			}
			values[v.Name] = value
		}
		h.Proof = h.Sign(req, cfg, []byte(dotenv.Render("", values)), current.JWTSecret)
		if h.Proof == "" {
			return contracts.ErrBackupInvalid
		}
		req.History = &h
		err := client.MigrateBackupIdentity(ctx, req)
		if errors.As(err, &failure) && failure.Status == 412 {
			return contracts.ErrBackupInvalid
		}
		if err == nil {
			slog.Info("verified historical runtime metadata repaired", "project_id", p.ID, "revision", req.Revision, "operation_id", h.Applied)
		}
		return err
	})
}

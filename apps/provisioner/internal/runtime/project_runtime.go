package runtime

import (
	"context"

	"supabase-manager/apps/provisioner/internal/compose"
)

// projectRuntime is bound to one validated slug under the workspace lock.
// Binding must be side-effect free. Only Backend authorizes a destructive
// action, and DownRuntime must always preserve persistent project data.
type projectRuntime interface {
	Start(context.Context) error
	Stop(context.Context) error
	Restart(context.Context) error
	DownRuntime(context.Context) error
	DeleteDatabaseConfig(ctx context.Context, projectID string) error
}

type composeRuntime struct {
	runner  LifecycleRunner
	project compose.ProjectRef
}

func (backend *Backend) bindComposeRuntime(slug string) (projectRuntime, error) {
	files, err := backend.projectFS.CurrentRuntimeFiles(slug)
	if err != nil {
		return nil, err
	}
	return composeRuntime{
		runner:  backend.runner,
		project: compose.ProjectRef{Slug: slug, Dir: files.ProjectDir, ComposeFile: files.ComposeFile, EnvFile: files.EnvFile},
	}, nil
}

func (r composeRuntime) Start(ctx context.Context) error {
	if err := r.runner.UpDatabase(ctx, r.project); err != nil {
		return err
	}
	if err := r.runner.VerifyDatabaseBootstrap(ctx, r.project); err != nil {
		return err
	}
	if err := r.runner.SynchronizeDatabaseRolePasswords(ctx, r.project); err != nil {
		return err
	}
	return r.runner.UpServices(ctx, r.project, "auth", "auth-templates", "rest", "meta", "studio", "api-gw")
}

func (r composeRuntime) Stop(ctx context.Context) error {
	return r.runner.Stop(ctx, r.project)
}

func (r composeRuntime) Restart(ctx context.Context) error {
	if err := r.runner.Restart(ctx, r.project); err != nil {
		return err
	}
	// Compose restart skips missing containers, including the template helper
	// on older installations.
	return r.runner.UpServices(ctx, r.project, "auth-templates")
}

func (r composeRuntime) DownRuntime(ctx context.Context) error {
	return r.runner.DownRuntime(ctx, r.project)
}

func (r composeRuntime) DeleteDatabaseConfig(ctx context.Context, projectID string) error {
	return r.runner.DeleteDatabaseConfig(ctx, r.project, projectID)
}

package runtime

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

type workspaceRunner interface {
	WorkspaceContainers(context.Context, compose.ProjectRef) (map[string]compose.WorkspaceContainer, error)
	RecycleWorkspaceContainers(context.Context, compose.ProjectRef, map[string]compose.WorkspaceContainer) (int, error)
	ClearDenoCache(context.Context, compose.ProjectRef, string, compose.WorkspaceContainer) (bool, error)
}

func (backend *Backend) workspaceLock(slug string) (*sync.RWMutex, error) {
	if _, err := backend.projectFS.ProjectPath(slug); err != nil {
		return nil, err
	}
	lock, _ := backend.workspaceLocks.LoadOrStore(slug, &sync.RWMutex{})
	return lock.(*sync.RWMutex), nil
}

// Runtime mutations already coordinate with each other through their existing
// admission paths. Cleanup needs exclusive access to their artifacts.
func (backend *Backend) beginRuntimeMutation(slug string) (func(), error) {
	lock, err := backend.workspaceLock(slug)
	if err != nil {
		return nil, err
	}
	if !lock.TryRLock() {
		return nil, contracts.ErrWorkspaceBusy
	}
	return lock.RUnlock, nil
}

func (backend *Backend) CleanWorkspace(ctx context.Context, slug string, options contracts.WorkspaceCleanupOptions) (contracts.WorkspaceCleanupResult, error) {
	result := contracts.WorkspaceCleanupResult{Warnings: []string{}}
	lock, err := backend.workspaceLock(slug)
	if err != nil {
		return result, err
	}
	if !lock.TryLock() {
		return result, contracts.ErrWorkspaceBusy
	}
	defer lock.Unlock()

	metadata, err := backend.projectFS.Metadata(slug)
	if err != nil && !errors.Is(err, projectfs.ErrNotFound) {
		return result, err
	}
	if metadata.Rotation != nil {
		return result, contracts.ErrWorkspaceRotation
	}
	ref, err := backend.projectFS.CurrentRuntimeFiles(slug)
	if err != nil {
		return result, err
	}
	runner, ok := backend.runner.(workspaceRunner)
	if !ok {
		return result, errors.New("workspace cleanup is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// Once started, let maintenance finish even if the browser disconnects.
	// In particular, services stopped to release the cache must be restarted.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Minute)
	defer cancel()
	project := compose.ProjectRef{Slug: slug, Dir: ref.ProjectDir, ComposeFile: ref.ComposeFile, EnvFile: ref.EnvFile}
	warn := func(message string, err error) {
		if err != nil {
			slog.Warn("project workspace cleanup incomplete", "slug", slug, "step", message)
			result.Warnings = append(result.Warnings, message)
		}
	}
	containers, inspectErr := runner.WorkspaceContainers(ctx, project)
	collector := containers["function-log-collector"]
	offline := inspectErr == nil && (collector.State == "" || collector.State == "exited" || collector.State == "created")
	result.TemporaryDirectories, result.FunctionLogFiles, err = backend.projectFS.CleanWorkspaceFiles(ctx, slug, offline)
	warn("Some workspace files could not be removed.", err)
	if inspectErr != nil {
		warn("Docker state could not be checked. Log and cache cleanup was skipped.", inspectErr)
		return result, nil
	}
	if options.ClearDenoCache {
		result.DenoCacheCleared, err = runner.ClearDenoCache(ctx, project, backend.provisionerImageRef, containers["functions"])
		warn("Deno cache cleanup or Edge Functions recovery could not be completed.", err)
	}
	if options.ClearContainerLogs {
		result.ContainerLogsCleared, err = runner.RecycleWorkspaceContainers(ctx, project, containers)
		warn("Some Docker container logs could not be cleared. Check service health.", err)
	}
	if collector.State == "running" {
		logs, err := backend.clearFunctionLogs(ctx, slug)
		result.FunctionLogs = logs.DeletedLogs
		result.FunctionLogFiles += logs.DeletedSnapshotFiles
		warn("The function log collector could not finish clearing logs.", err)
	} else if !offline {
		result.Warnings = append(result.Warnings, "Function logs were skipped because the collector is changing state.")
	}
	return result, nil
}

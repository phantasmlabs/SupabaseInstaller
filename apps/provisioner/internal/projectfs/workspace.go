package projectfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"

	"supabase-manager/internal/contracts"
)

var (
	runtimeCandidateName = regexp.MustCompile(`^\.candidate-[0-9]+$`)
	functionStageName    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}-[0-9]+$`)
	offlineLogFileName   = regexp.MustCompile(`^(function-logs\.db(-wal|-shm|-journal)?|function-logs\.read\.db|health\.json|\.function-logs-read-[0-9]+\.db(-journal)?)$`)
)

// CleanWorkspaceFiles removes only files created by interrupted Manager
// operations. The caller holds the project's runtime maintenance lock.
func (r *Root) CleanWorkspaceFiles(ctx context.Context, slug string, collectorOffline bool) (directories, logFiles int, err error) {
	if _, err := r.ProjectPath(slug); err != nil {
		return 0, 0, err
	}
	base, err := os.OpenRoot(r.base)
	if err != nil {
		return 0, 0, err
	}
	defer base.Close()
	project, err := openWorkspaceDirectory(base, slug)
	if project == nil {
		return 0, 0, err
	}
	defer project.Close()
	directories, runtimeErr := cleanWorkspaceDirectory(ctx, project, []string{".manager-runtime"}, runtimeCandidateName, true)
	var logsErr error
	if collectorOffline {
		logFiles, logsErr = cleanWorkspaceDirectory(ctx, project, []string{".manager-runtime", "function-logs"}, offlineLogFileName, false)
	}
	stages, stagesErr := cleanFunctionStages(ctx, project)
	return directories + stages, logFiles, errors.Join(runtimeErr, logsErr, stagesErr)
}

func cleanFunctionStages(ctx context.Context, project *os.Root) (int, error) {
	manager, err := openWorkspaceDirectory(project, "volumes", "functions", ".manager")
	if manager == nil {
		return 0, err
	}
	defer manager.Close()
	names, err := fs.ReadDir(manager.FS(), ".")
	if err != nil {
		return 0, err
	}
	var removed int
	for _, dir := range names {
		if !dir.IsDir() || contracts.ValidateFunctionName(dir.Name()) != nil {
			continue
		}
		count, err := cleanWorkspaceDirectory(ctx, manager, []string{dir.Name(), "staging"}, functionStageName, true)
		removed += count
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

func cleanWorkspaceDirectory(ctx context.Context, parent *os.Root, path []string, pattern *regexp.Regexp, directories bool) (int, error) {
	root, err := openWorkspaceDirectory(parent, path...)
	if root == nil {
		return 0, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, err
	}
	var removed int
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		matchesType := directories && entry.IsDir() || !directories && entry.Type().IsRegular()
		if !matchesType || !pattern.MatchString(entry.Name()) {
			continue
		}
		if directories {
			err = root.RemoveAll(entry.Name())
		} else {
			err = root.Remove(entry.Name())
		}
		if err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// Open each component without accepting symlinks, including links to other
// directories within the same project root.
func openWorkspaceDirectory(parent *os.Root, paths ...string) (*os.Root, error) {
	var current *os.Root
	for _, component := range paths {
		next, err := openWorkspaceChild(parent, component)
		if current != nil {
			_ = current.Close()
		}
		if err != nil || next == nil {
			return nil, err
		}
		current, parent = next, next
	}
	return current, nil
}

func openWorkspaceChild(parent *os.Root, component string) (*os.Root, error) {
	info, err := parent.Lstat(component)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workspace path is not a managed directory")
	}
	root, err := parent.OpenRoot(component)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, fmt.Errorf("workspace directory changed during cleanup")
	}
	return root, nil
}

package compose

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type WorkspaceContainer struct {
	ID    string
	State string
}

func (r *Runner) WorkspaceContainers(ctx context.Context, project ProjectRef) (map[string]WorkspaceContainer, error) {
	format := `{{.ID}} {{.State}} {{.Label "com.docker.compose.service"}} {{.Label "com.docker.compose.oneoff"}}`
	args := []string{"ps", "--all", "--no-trunc", "--filter", "label=com.docker.compose.project=supabase-manager-" + project.Slug, "--format", format}
	output, err := r.executor.Run(ctx, "docker", args, nil)
	if err != nil {
		return nil, err
	}
	containers := make(map[string]WorkspaceContainer)
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 3 || len(fields) > 4 {
			return nil, errors.New("invalid project container listing")
		}
		if len(fields) == 4 && strings.EqualFold(fields[3], "true") {
			continue
		}
		service := fields[2]
		if _, exists := containers[service]; exists {
			return nil, errors.New("multiple containers for a managed project service")
		}
		containers[service] = WorkspaceContainer{ID: fields[0], State: fields[1]}
	}
	return containers, nil
}

// RecycleWorkspaceContainers clears Docker-managed log files through the
// daemon, retaining mounted volumes and the running/stopped state.
func (r *Runner) RecycleWorkspaceContainers(ctx context.Context, project ProjectRef, containers map[string]WorkspaceContainer) (int, error) {
	if len(containers) == 0 {
		return 0, nil
	}
	output, err := r.executor.Run(ctx, "docker", append(r.baseArgs(project), "config", "--services"), nil)
	if err != nil {
		return 0, err
	}
	var running, stopped []string
	var skipped bool
	for _, service := range strings.Fields(string(output)) {
		container, exists := containers[service]
		if !exists {
			continue
		}
		if _, managed := composeServices[service]; !managed {
			skipped = true
			continue
		}
		switch container.State {
		case "running":
			running = append(running, service)
		case "exited", "created":
			stopped = append(stopped, service)
		default:
			skipped = true
		}
	}
	if len(running)+len(stopped) < len(containers) {
		skipped = true
	}
	slices.Sort(running)
	slices.Sort(stopped)
	var count int
	common := []string{"up", "--force-recreate", "--no-build", "--pull", "never", "--no-deps"}
	if len(running) > 0 {
		args := append(slices.Clone(common), "-d", "--wait", "--wait-timeout", "90")
		if err := r.run(ctx, project, append(args, running...)...); err != nil {
			recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			retry := append([]string{"up", "-d", "--no-build", "--pull", "never", "--no-deps", "--wait", "--wait-timeout", "90"}, running...)
			return count, errors.Join(err, r.run(recoveryCtx, project, retry...))
		}
		count += len(running)
	}
	if len(stopped) > 0 {
		if err := r.run(ctx, project, append(append(common, "--no-start"), stopped...)...); err != nil {
			return count, err
		}
		count += len(stopped)
	}
	if skipped {
		return count, errors.New("some containers are no longer managed or are changing state")
	}
	return count, nil
}

func (r *Runner) ClearDenoCache(ctx context.Context, project ProjectRef, image string, functions WorkspaceContainer) (cleared bool, resultErr error) {
	projectName := "supabase-manager-" + project.Slug
	volume := projectName + "_deno-cache"
	volumes, err := r.executor.Run(ctx, "docker", []string{"volume", "ls", "--quiet",
		"--filter", "label=com.docker.compose.project=" + projectName,
		"--filter", "label=com.docker.compose.volume=deno-cache"}, nil)
	if err != nil {
		return false, err
	}
	names := strings.Fields(string(volumes))
	if len(names) == 0 {
		return false, nil
	}
	if len(names) != 1 || names[0] != volume || image == "" {
		return false, errors.New("cannot verify the managed Deno cache")
	}
	driver, err := r.executor.Run(ctx, "docker", []string{"volume", "inspect", "--format", "{{.Driver}} {{len .Options}}", volume}, nil)
	if err != nil || strings.TrimSpace(string(driver)) != "local 0" {
		return false, errors.Join(err, errors.New("Deno cache is not a standard local volume"))
	}
	consumersArgs := []string{"ps", "--quiet", "--no-trunc", "--filter", "volume=" + volume}
	consumers, err := r.executor.Run(ctx, "docker", consumersArgs, nil)
	if err != nil {
		return false, err
	}
	active := strings.Fields(string(consumers))
	if len(active) > 0 {
		if len(active) != 1 || functions.State != "running" || active[0] != functions.ID {
			return false, errors.New("Deno cache is in use by another container")
		}
		defer func() {
			recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			resultErr = errors.Join(resultErr, r.run(recoveryCtx, project, "up", "-d", "--no-deps", "--no-recreate", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "90", "functions"))
		}()
		if _, err := r.executor.Run(ctx, "docker", []string{"stop", functions.ID}, nil); err != nil {
			return false, err
		}
	}
	consumers, err = r.executor.Run(ctx, "docker", consumersArgs, nil)
	if err != nil || len(strings.Fields(string(consumers))) > 0 {
		return false, errors.Join(err, errors.New("could not verify that the Deno cache is offline"))
	}
	args := []string{"run", "--rm", "--pull", "never", "--network", "none", "--read-only",
		"--cap-drop=ALL", "--cap-add=DAC_OVERRIDE", "--cap-add=FOWNER",
		"--mount", "type=volume,src=" + volume + ",dst=/cache,volume-nocopy", "--entrypoint", "/bin/sh", image,
		"-ec", "find /cache -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +"}
	if _, err := r.executor.Run(ctx, "docker", args, nil); err != nil {
		return false, fmt.Errorf("empty managed Deno cache: %w", err)
	}
	return true, nil
}

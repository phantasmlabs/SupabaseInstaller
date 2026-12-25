package compose

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const bootstrapOwnerLabel = "io.supabase-manager.bootstrap-owner"
const databaseProjectLabel = "io.supabase-manager.project-id"

// ReserveDatabaseConfig claims the standard Compose db-config volume before
// the first up. Keep the rendered Compose definition unchanged for subsequent
// updates. Never adopt a previous installation, even if it uses the same slug.
func (r *Runner) ReserveDatabaseConfig(ctx context.Context, project ProjectRef, projectID string) (func(context.Context) error, error) {
	if project.Writer != nil {
		return nil, errLocalDatabase
	}
	if projectID == "" {
		return nil, errors.New("database configuration requires a server identity")
	}
	projectName := "supabase-manager-" + project.Slug
	name := projectName + "_db-config"
	projectLabel := "com.docker.compose.project=" + projectName
	volumeLabel := "com.docker.compose.volume=db-config"
	for _, args := range [][]string{
		{"volume", "ls", "-q", "--filter", "name=" + name},
		{"volume", "ls", "-q", "--filter", "label=" + projectLabel, "--filter", "label=" + volumeLabel},
		{"ps", "-aq", "--filter", "label=" + projectLabel},
	} {
		output, err := r.executor.Run(ctx, "docker", args, nil)
		if err != nil {
			return nil, fmt.Errorf("inspect fresh database resources: %w", err)
		}
		matches := strings.Fields(string(output))
		// Docker's name filter also returns unrelated volumes with a matching
		// substring. The project + volume label query handles custom names.
		if args[len(args)-1] == "name="+name && !slices.Contains(matches, name) {
			continue
		}
		if len(matches) != 0 {
			return nil, errors.New("fresh initialization requires an unused db-config volume and Compose project")
		}
	}

	// Docker volume create returns success for an existing name. The random
	// label distinguishes the creator from a request that lost that race.
	owner := rand.Text()
	args := []string{"volume", "create", "--label", projectLabel, "--label", volumeLabel, "--label", bootstrapOwnerLabel + "=" + owner, "--label", databaseProjectLabel + "=" + projectID, name}
	if _, err := r.executor.Run(ctx, "docker", args, nil); err != nil {
		return nil, fmt.Errorf("reserve fresh db-config volume: %w", err)
	}
	verify := func(ctx context.Context) error {
		format := `{{index .Labels "` + bootstrapOwnerLabel + `"}}`
		value, err := r.executor.Run(ctx, "docker", []string{"volume", "inspect", "--format", format, name}, nil)
		if err != nil {
			return fmt.Errorf("verify fresh db-config volume: %w", err)
		}
		if strings.TrimSpace(string(value)) != owner {
			return errors.New("fresh db-config volume ownership changed")
		}
		return nil
	}
	if err := verify(ctx); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		if err := verify(ctx); err != nil {
			return err
		}
		if _, err := r.executor.Run(ctx, "docker", []string{"volume", "rm", name}, nil); err != nil {
			return fmt.Errorf("remove fresh db-config volume: %w", err)
		}
		return nil
	}, nil
}

// DeleteDatabaseConfig is only called after confirmation and a metadata
// identity match. Never remove volumes by label alone. Pre-upgrade Compose
// volumes have a version label instead of Manager's reservation labels.
func (r *Runner) DeleteDatabaseConfig(ctx context.Context, project ProjectRef, projectID string) error {
	if project.Writer != nil {
		return errLocalDatabase
	}
	if projectID == "" {
		return errors.New("database configuration requires a server identity")
	}
	projectName := "supabase-manager-" + project.Slug
	name := projectName + "_db-config"
	output, err := r.executor.Run(ctx, "docker", []string{"volume", "ls", "-q", "--filter", "name=" + name}, nil)
	if err != nil {
		return fmt.Errorf("list server database configuration volume: %w", err)
	}
	if !slices.Contains(strings.Fields(string(output)), name) {
		return nil
	}
	if err := r.checkDatabaseConfigOwner(ctx, project.Slug, projectID); err != nil {
		return err
	}
	if _, err := r.executor.Run(ctx, "docker", []string{"volume", "rm", name}, nil); err != nil {
		return fmt.Errorf("remove server database configuration volume: %w", err)
	}
	return nil
}

func (r *Runner) checkDatabaseConfigOwner(ctx context.Context, slug, projectID string) error {
	projectName := "supabase-manager-" + slug
	name := projectName + "_db-config"
	raw, err := r.executor.Run(ctx, "docker", []string{"volume", "inspect", "--format", "{{json .Labels}}", name}, nil)
	var labels map[string]string
	if err != nil || json.Unmarshal(raw, &labels) != nil || labels["com.docker.compose.project"] != projectName || labels["com.docker.compose.volume"] != "db-config" {
		return errors.New("cannot verify server database configuration volume")
	}
	if labels[databaseProjectLabel] != projectID && !(labels[databaseProjectLabel] == "" && labels[bootstrapOwnerLabel] == "" && labels["com.docker.compose.version"] != "") {
		return errors.New("server database configuration volume identity changed")
	}
	return nil
}

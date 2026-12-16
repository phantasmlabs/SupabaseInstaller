package runtime

import (
	"errors"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

// checkInitialDatabaseMounts binds the two fresh reservations to the actual
// rendered service. A template redirecting either mount to a named restore
// target must be rejected before calling Compose.
func checkInitialDatabaseMounts(rendered string) error {
	var model struct {
		Volumes  map[string]map[string]any
		Services struct {
			DB struct {
				Environment map[string]any
				Volumes     []string
			}
		}
	}
	unsafe := errors.New("fresh initialization requires the standard PGDATA and db-config mounts")
	if err := yaml.Unmarshal([]byte(rendered), &model); err != nil {
		return unsafe
	}
	if config, ok := model.Volumes["db-config"]; !ok || len(config) != 0 {
		return unsafe
	}
	db := model.Services.DB
	if _, custom := db.Environment["PGDATA"]; custom {
		return unsafe
	}
	required := map[string]string{
		"/var/lib/postgresql/data": "./volumes/db/data",
		"/etc/postgresql-custom":   "db-config",
	}
	for _, mount := range db.Volumes {
		source, rest, _ := strings.Cut(mount, ":")
		target, _, _ := strings.Cut(rest, ":")
		target = path.Clean(target)
		for dest, expected := range required {
			if strings.HasPrefix(target, dest+"/") || target == dest && source != expected {
				return unsafe
			}
			if target == dest {
				required[dest] = "" // a second binding for this destination is ambiguous
			}
		}
	}
	for _, missing := range required {
		if missing != "" {
			return unsafe
		}
	}
	return nil
}

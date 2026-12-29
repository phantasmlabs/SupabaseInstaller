package haapp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
)

var (
	runtimeProject = regexp.MustCompile("^sbi-replicas-[0-9a-f]{32}$")
	runtimeSlug    = regexp.MustCompile("^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$")
	generationName = regexp.MustCompile("^generation-[0-9]+$")
	replicaID      = regexp.MustCompile("^[0-9a-f]{64}$")
	errGeneration  = errors.New("invalid HA application generation")
	errReplica     = errors.New("HA replica identity or state mismatch")
)

type runtimeCommand func(context.Context, ...string) ([]byte, error)

// Runtime owns only rest and functions in a dedicated Compose project. Its
// immutable generation paths remain part of each container's ownership proof.
type Runtime struct {
	mu          sync.Mutex
	ref         compose.ProjectRef
	project     string
	counts      map[string]int
	fingerprint [32]byte
	run         runtimeCommand
}

func NewRuntime(ref compose.ProjectRef, project string, rest, functions int) (*Runtime, error) {
	if !runtimeProject.MatchString(project) || ref.Writer == nil || !ref.Writer.Valid() || !runtimeSlug.MatchString(ref.Slug) || !filepath.IsAbs(ref.Dir) || filepath.Clean(ref.Dir) != ref.Dir || filepath.Base(ref.Dir) != ref.Slug || strings.ContainsAny(ref.Dir, ",\r\n") || rest < 1 || rest > 100 || functions < 1 || functions > 100 {
		return nil, errGeneration
	}
	r := &Runtime{ref: ref, project: project, counts: map[string]int{"rest": rest, "functions": functions}, run: runDocker}
	sum, err := r.generation()
	if err != nil {
		return nil, err
	}
	r.fingerprint = sum
	return r, nil
}

func runDocker(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	// Never inherit Compose overrides or project secrets from the host.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.New("HA application Docker command failed")
	}
	return out, nil
}

func (r *Runtime) generation() ([32]byte, error) {
	var zero [32]byte
	base := filepath.Join(r.ref.Dir, ".manager-runtime")
	target, err := os.Readlink(filepath.Join(base, "current"))
	if err != nil || !generationName.MatchString(filepath.Base(target)) || target != filepath.Join("generations", filepath.Base(target)) {
		return zero, errGeneration
	}
	dir := filepath.Join(base, target)
	if r.ref.ComposeFile != filepath.Join(dir, "docker-compose.yml") || r.ref.EnvFile != filepath.Join(dir, ".env") {
		return zero, errGeneration
	}
	for _, p := range []string{r.ref.Dir, base, filepath.Join(base, "generations"), dir} {
		if info, err := os.Lstat(p); err != nil || !info.IsDir() {
			return zero, errGeneration
		}
	}
	h := sha256.New()
	for _, name := range []string{"docker-compose.yml", ".env", ".env.functions"} {
		p := filepath.Join(dir, name)
		if info, err := os.Lstat(p); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return zero, errGeneration
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return zero, errGeneration
		}
		sum := sha256.Sum256(data)
		clear(data)
		h.Write(sum[:])
	}
	return [32]byte(h.Sum(nil)), nil
}

func (r *Runtime) compose(ctx context.Context, args ...string) ([]byte, error) {
	base := []string{"compose", "--file", r.ref.ComposeFile, "--env-file", r.ref.EnvFile, "--project-directory", r.ref.Dir, "--project-name", r.project}
	return r.run(ctx, append(base, args...)...)
}

func (r *Runtime) validate(ctx context.Context) error {
	if sum, err := r.generation(); err != nil || sum != r.fingerprint {
		return errGeneration
	}
	raw, err := r.compose(ctx, "config", "--format", "json")
	defer clear(raw)
	var plan struct {
		Name     string
		Services map[string]struct {
			Image         string
			Ports         []json.RawMessage
			Privileged    bool
			Build         json.RawMessage
			NetworkMode   string `json:"network_mode"`
			ContainerName string `json:"container_name"`
			Deploy        struct{ Replicas *int }
		}
		Networks map[string]struct {
			Name     string
			External bool
		}
	}
	if err != nil || json.Unmarshal(raw, &plan) != nil || plan.Name != r.project || plan.Networks["default"].Name != r.project+"_default" {
		return errGeneration
	}
	if _, ok := plan.Services["db"]; ok {
		return errGeneration
	}
	if _, ok := plan.Services["ha-admin"]; !ok {
		return errGeneration
	}
	for name, n := range r.counts {
		s := plan.Services[name]
		count := 1
		if s.Deploy.Replicas != nil {
			count = *s.Deploy.Replicas
		}
		if count != n || s.Image == "" || s.ContainerName != "" || s.NetworkMode != "" || s.Privileged || len(s.Build) > 0 || len(s.Ports) > 0 {
			return errGeneration
		}
	}
	if plan.Networks["default"].External {
		internal, err := r.run(ctx, "network", "inspect", "--format", "{{.Internal}}", r.project+"_default")
		if err != nil || strings.TrimSpace(string(internal)) != "true" {
			return errGeneration
		}
	}
	return nil
}

type replica struct {
	ID         string
	Config     struct{ Labels map[string]string }
	HostConfig struct {
		NetworkMode                 string
		PortBindings                map[string]json.RawMessage
		PublishAllPorts, Privileged bool
	}
	State struct {
		Running, Paused, Restarting, Dead bool
		Health                            *struct{ Status string }
	}
}

// inventory checks ownership before any mutation, including after a partial
// start. Order IDs by Compose's replica number rather than Docker creation time.
func (r *Runtime) inventory(ctx context.Context, complete, healthy bool) (map[string][]string, error) {
	out, err := r.run(ctx, "container", "ls", "-aq", "--no-trunc", "--filter", "label=com.docker.compose.project="+r.project)
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(out))
	result := map[string][]string{}
	for k, n := range r.counts {
		result[k] = make([]string, n)
	}
	if len(ids) > r.counts["rest"]+r.counts["functions"] {
		return nil, errReplica
	}
	if len(ids) > 0 {
		seen := map[string]bool{}
		for _, id := range ids {
			if !replicaID.MatchString(id) || seen[id] {
				return nil, errReplica
			}
			seen[id] = true
		}
		raw, err := r.run(ctx, append([]string{"container", "inspect"}, ids...)...)
		defer clear(raw)
		var items []replica
		if err != nil || json.Unmarshal(raw, &items) != nil || len(items) != len(ids) {
			return nil, errReplica
		}
		for _, c := range items {
			labels := c.Config.Labels
			const prefix = "com.docker.compose."
			svc := labels[prefix+"service"]
			number, err := strconv.Atoi(labels[prefix+"container-number"])
			if !seen[c.ID] || err != nil || number < 1 || number > r.counts[svc] || result[svc][number-1] != "" ||
				labels[prefix+"project"] != r.project || labels[prefix+"project.config_files"] != r.ref.ComposeFile || labels[prefix+"project.working_dir"] != r.ref.Dir ||
				!strings.EqualFold(labels[prefix+"oneoff"], "false") || c.HostConfig.NetworkMode == "host" || strings.HasPrefix(c.HostConfig.NetworkMode, "container:") || len(c.HostConfig.PortBindings) > 0 || c.HostConfig.PublishAllPorts || c.HostConfig.Privileged {
				return nil, errReplica
			}
			delete(seen, c.ID)
			if complete && (!c.State.Running || c.State.Paused || c.State.Restarting || c.State.Dead || healthy && (c.State.Health == nil || c.State.Health.Status != "healthy")) {
				return nil, fmt.Errorf("%s replica %d: %w", svc, number, errReplica)
			}
			result[svc][number-1] = c.ID
		}
	}
	if complete && (slices.Contains(result["rest"], "") || slices.Contains(result["functions"], "")) {
		return nil, errReplica
	}
	return result, nil
}

func (r *Runtime) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.validate(ctx); err != nil {
		return err
	}
	if _, err := r.inventory(ctx, false, false); err != nil {
		return err
	}
	// Compose also loads the Functions environment through current. Reject
	// selection changes that raced configuration validation or inventory.
	if sum, err := r.generation(); err != nil || sum != r.fingerprint {
		return errGeneration
	}
	if _, err := r.compose(ctx, "up", "-d", "--no-deps", "--no-recreate", "--no-build", "--pull", "never", "rest", "functions"); err != nil {
		return err
	}
	if _, err := r.inventory(ctx, true, false); err != nil {
		return err
	}
	if sum, err := r.generation(); err != nil || sum != r.fingerprint {
		return errGeneration
	}
	return nil
}

// IDs checks process state; Check additionally requires passing Docker health
// checks. Applications can still be warming up immediately after Start.
func (r *Runtime) IDs(ctx context.Context) (map[string][]string, error) { return r.observe(ctx, false) }
func (r *Runtime) Check(ctx context.Context) error                      { _, err := r.observe(ctx, true); return err }
func (r *Runtime) observe(ctx context.Context, healthy bool) (map[string][]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sum, err := r.generation(); err != nil || sum != r.fingerprint {
		return nil, errGeneration
	}
	return r.inventory(ctx, true, healthy)
}

// Stop uses verified immutable IDs. It never invokes project-wide down,
// removes data, or depends on the current generation still being selected.
func (r *Runtime) Stop(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	members, err := r.inventory(ctx, false, false)
	if err != nil {
		return err
	}
	var ids []string
	for _, group := range members {
		for _, id := range group {
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	_, err = r.run(ctx, append([]string{"container", "stop", "--time", "15"}, ids...)...)
	return err
}

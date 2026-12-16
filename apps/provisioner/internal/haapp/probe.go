package haapp

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var probeProject = regexp.MustCompile(`^sbi-replicas-[a-f0-9]{32}$`)
var probeContainer = regexp.MustCompile(`^[a-f0-9]{64}$`)

type probeCommand func(context.Context, ...string) ([]byte, error)
type probeTarget struct{ id, url string }

const probeScript = `
fetch(process.argv[1], {signal: AbortSignal.timeout(2000), redirect: 'error'})
  .then(response => process.exit(response.status === 200 ? 0 : 1))
  .catch(() => process.exit(1))
`

// Probe checks the local HTTP handler in every replica's own network namespace.
// Re-list the containers before accepting the result so a replacement cannot
// inherit a passing observation. Functions must provide an open /health route.
func Probe(ctx context.Context, project string, rest, functions int) error {
	return probeUntil(ctx, project, rest, functions, func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", args...).Output()
	}, time.Second)
}

func probeUntil(ctx context.Context, project string, rest, functions int, run probeCommand, interval time.Duration) error {
	if !probeProject.MatchString(project) || rest < 1 || rest > 100 || functions < 1 || functions > 100 {
		return errors.New("invalid HA replica probe input")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var last error
	for ctx.Err() == nil {
		last = probeOnce(ctx, project, rest, functions, run)
		if last == nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
		case <-time.After(interval):
		}
	}
	if last != nil {
		return fmt.Errorf("%v: %w", last, ctx.Err())
	}
	return ctx.Err()
}

func probeInventory(ctx context.Context, project string, rest, functions int, run probeCommand) ([]probeTarget, error) {
	seen := map[string]bool{}
	targets := make([]probeTarget, 0, rest+functions)
	for _, svc := range []struct {
		name, url string
		count     int
	}{
		{"rest", "http://127.0.0.1:3000/", rest},
		{"functions", "http://127.0.0.1:9000/health", functions},
	} {
		raw, err := run(ctx, "container", "ls", "--all", "--no-trunc", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service="+svc.name, "--format", "{{.ID}} {{.State}}")
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if err != nil || len(lines) != svc.count {
			return nil, fmt.Errorf("cannot confirm %s replica count", svc.name)
		}
		slices.Sort(lines)
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) != 2 || !probeContainer.MatchString(fields[0]) || seen[fields[0]] || fields[1] != "running" {
				return nil, fmt.Errorf("invalid or stopped %s replica", svc.name)
			}
			seen[fields[0]] = true
			targets = append(targets, probeTarget{fields[0], svc.url})
		}
	}
	return targets, nil
}

func probeOnce(ctx context.Context, project string, rest, functions int, run probeCommand) error {
	targets, err := probeInventory(ctx, project, rest, functions, run)
	if err != nil {
		return err
	}
	// Keep the number of transient clients bounded even for large deployments.
	slots := make(chan struct{}, 4)
	failures := make([]bool, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Go(func() {
			defer func() { <-slots }()
			check, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			_, err := run(check, "run", "--pull=never", "--rm", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user", "65534:65534", "--network", "container:"+target.id, "--entrypoint", "node", "supabase/postgres-meta:v0.100.1", "-e", probeScript, target.url)
			failures[i] = err != nil || check.Err() != nil
		})
	}
	wg.Wait()
	if slices.Contains(failures[:rest], true) {
		return errors.New("PostgREST HTTP probe failed")
	}
	if slices.Contains(failures[rest:], true) {
		return errors.New("Functions HTTP probe failed")
	}
	after, err := probeInventory(ctx, project, rest, functions, run)
	if err != nil {
		return err
	}
	if !slices.Equal(targets, after) {
		return errors.New("HA replicas changed during probe")
	}
	return nil
}

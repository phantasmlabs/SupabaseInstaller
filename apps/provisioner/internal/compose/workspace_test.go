package compose

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestWorkspaceRecyclesOnlySelectedExistingContainersAndKeepsStopState(t *testing.T) {
	executor := &sequenceExecutor{results: []executorResult{{output: []byte("db\nfunctions\nstudio\n")}}}
	runner := NewRunner(executor)
	count, err := runner.RecycleWorkspaceContainers(context.Background(), ProjectRef{Slug: "bee", Dir: "/projects/bee"}, map[string]WorkspaceContainer{
		"db": {State: "running"}, "functions": {State: "exited"},
	})
	if err != nil || count != 2 || len(executor.calls) != 3 {
		t.Fatalf("recycle = %d, %v, calls=%v", count, err, executor.calls)
	}
	for _, call := range executor.calls[1:] {
		if !slices.Contains(call, "--force-recreate") || !slices.Contains(call, "--no-deps") || slices.Contains(call, "--renew-anon-volumes") || slices.Contains(call, "studio") {
			t.Fatalf("unexpected scope: %v", call)
		}
	}
	if !slices.Contains(executor.calls[1], "--wait") || !slices.Contains(executor.calls[1], "db") || !slices.Contains(executor.calls[2], "--no-start") || !slices.Contains(executor.calls[2], "functions") {
		t.Fatalf("container state was not preserved: %v", executor.calls)
	}
}

func TestWorkspaceDenoCleanupRestartsOnlyFunctionsAfterCacheFailure(t *testing.T) {
	cacheError := errors.New("cache removal failed")
	executor := &sequenceExecutor{results: []executorResult{
		{output: []byte("supabase-manager-bee_deno-cache\n")},
		{output: []byte("local 0\n")},
		{output: []byte("functions-id\n")},
		{}, {}, {err: cacheError},
	}}
	runner := NewRunner(executor)
	cleared, err := runner.ClearDenoCache(context.Background(), ProjectRef{Slug: "bee", Dir: "/projects/bee"}, "provisioner:local", WorkspaceContainer{ID: "functions-id", State: "running"})
	if cleared || !errors.Is(err, cacheError) || len(executor.calls) != 7 {
		t.Fatalf("clear cache = %v, %v, calls=%v", cleared, err, executor.calls)
	}
	if !slices.Equal(executor.calls[3], []string{"stop", "functions-id"}) || !slices.Contains(executor.calls[5], "type=volume,src=supabase-manager-bee_deno-cache,dst=/cache,volume-nocopy") || !strings.HasSuffix(strings.Join(executor.calls[6], " "), "--wait-timeout 90 functions") {
		t.Fatalf("unexpected cache cleanup and recovery: %v", executor.calls)
	}
}

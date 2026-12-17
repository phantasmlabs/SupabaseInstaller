package runtime

import (
	"context"
	"errors"
	"slices"
	"testing"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

type recordedRuntime struct{ calls []string }

func (r *recordedRuntime) Start(context.Context) error {
	r.calls = append(r.calls, "start")
	return nil
}
func (r *recordedRuntime) Stop(context.Context) error {
	r.calls = append(r.calls, "stop")
	return nil
}
func (r *recordedRuntime) Restart(context.Context) error {
	r.calls = append(r.calls, "restart")
	return nil
}
func (r *recordedRuntime) DownRuntime(context.Context) error {
	r.calls = append(r.calls, "down")
	return nil
}
func (r *recordedRuntime) DeleteDatabaseConfig(_ context.Context, id string) error {
	r.calls = append(r.calls, "delete-config:"+id)
	return nil
}

func TestLifecycleRuntimeBoundary(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := root.UpdateMetadata("bee", func(m *projectfs.Metadata) error {
		m.ProjectID, m.ProjectName, m.Revision = "p", "Bee", 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A runtime should not have to provide a Compose runner for these actions.
	backend := NewBackend(root, nil, staticInspector{})
	project := &recordedRuntime{}
	backend.bindRuntime = func(slug string) (projectRuntime, error) {
		if slug != "bee" {
			t.Fatalf("bound unexpected or invalid slug %q", slug)
		}
		return project, nil
	}
	req := contracts.LifecycleRequest{Slug: "../bee", ProjectID: "p", Action: contracts.LifecycleStart}
	if err := backend.Lifecycle(t.Context(), req); err == nil {
		t.Fatal("accepted invalid slug")
	}
	req.Slug = "bee"
	for _, action := range []contracts.LifecycleAction{
		contracts.LifecycleStart, contracts.LifecycleStop, contracts.LifecycleRestart, contracts.LifecycleDeleteRuntime,
	} {
		req.Action = action
		if err := backend.Lifecycle(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	req.Action = contracts.LifecycleDeleteData
	if err := backend.Lifecycle(t.Context(), req); err == nil {
		t.Fatal("accepted unconfirmed deletion")
	}
	req.ConfirmProjectName = "Bee"
	if err := backend.Lifecycle(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(project.calls, []string{"start", "stop", "restart", "down", "down", "delete-config:p"}) {
		t.Fatalf("runtime calls %v", project.calls)
	}
}

func TestLifecycleRuntimeBindingFailureDoesNotFallBack(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	runner := &recordingRunner{}
	backend := NewBackend(root, runner, staticInspector{})
	failure := errors.New("runtime unavailable")
	backend.bindRuntime = func(string) (projectRuntime, error) { return nil, failure }
	err = backend.Lifecycle(t.Context(), contracts.LifecycleRequest{Slug: "bee", Action: contracts.LifecycleStart})
	if !errors.Is(err, failure) || len(runner.calls) != 0 {
		t.Fatalf("error %v, fallback calls %v", err, runner.calls)
	}
}

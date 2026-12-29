package haapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/internal/contracts"
)

func runtimeFixture(t *testing.T) (*Runtime, []replica) {
	t.Helper()
	base := filepath.Join(t.TempDir(), "sample")
	target := "generations/generation-102"
	dir := filepath.Join(base, ".manager-runtime", target)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(base, ".manager-runtime", "current")); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{".env", ".env.functions", "docker-compose.yml"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	project := "sbi-replicas-" + strings.Repeat("d", 32)
	ref := compose.ProjectRef{Slug: "sample", Dir: base, ComposeFile: filepath.Join(dir, "docker-compose.yml"), EnvFile: filepath.Join(dir, ".env"), Writer: &contracts.HAWriterEndpoint{Host: "writer.test", Port: 5432}}
	r, err := NewRuntime(ref, project, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	var members []replica
	for i, svc := range []string{"rest", "functions", "rest"} {
		var m replica
		m.ID = fmt.Sprintf("%064x", i+1)
		m.State.Running = true
		m.State.Health = &struct{ Status string }{"healthy"}
		m.Config.Labels = map[string]string{
			"com.docker.compose.project":              project,
			"com.docker.compose.project.config_files": ref.ComposeFile,
			"com.docker.compose.project.working_dir":  ref.Dir,
			"com.docker.compose.oneoff":               "False",
			"com.docker.compose.service":              svc,
			"com.docker.compose.container-number":     []string{"2", "1", "1"}[i],
		}
		members = append(members, m)
	}
	return r, members
}

func runtimeMock(t *testing.T, r *Runtime, members *[]replica, extra string) runtimeCommand {
	return func(ctx context.Context, a ...string) ([]byte, error) {
		t.Helper()
		switch {
		case a[0] == "compose" && slices.Contains(a, "config"):
			return []byte(fmt.Sprintf(`{"name":%q,"networks":{"default":{"name":%q}},"services":{"ha-admin":{},"rest":{"image":"rest","deploy":{"replicas":2}%s},"functions":{"image":"functions"}}}`, r.project, r.project+"_default", extra)), nil
		case a[0] == "container" && a[1] == "ls":
			var ids []string
			for _, m := range *members {
				ids = append(ids, m.ID)
			}
			return []byte(strings.Join(ids, "\n")), nil
		case a[0] == "container" && a[1] == "inspect":
			return json.Marshal(*members)
		default:
			t.Fatalf("unexpected operation %q", a)
			return nil, errors.New("unexpected operation")
		}
	}
}

func TestRuntimeLifecycle(t *testing.T) {
	r, expected := runtimeFixture(t)
	var members []replica
	mock := runtimeMock(t, r, &members, "")
	started, stopped := false, false
	r.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[0] == "compose" && slices.Contains(a, "up") {
			if !slices.Equal(a[9:], []string{"up", "-d", "--no-deps", "--no-recreate", "--no-build", "--pull", "never", "rest", "functions"}) {
				t.Fatalf("wrong start args: %q", a)
			}
			members = expected
			started = true
			return nil, nil
		}
		if a[0] == "container" && a[1] == "stop" {
			if len(a) != 7 {
				t.Fatal("wrong target count")
			}
			for _, m := range members {
				if !slices.Contains(a[4:], m.ID) {
					t.Fatal("foreign container")
				}
			}
			stopped = true
			return nil, nil
		}
		return mock(ctx, a...)
	}
	if err := r.Start(t.Context()); err != nil || !started {
		t.Fatal("startup", err)
	}
	if err := r.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	ids, err := r.IDs(t.Context())
	if err != nil || !slices.Equal(ids["rest"], []string{members[2].ID, members[0].ID}) {
		t.Fatal("IDs not in slot order")
	}
	members[1].State.Health.Status = "starting"
	if r.Check(t.Context()) == nil {
		t.Fatal("unready member accepted")
	}
	if err := os.WriteFile(r.ref.EnvFile, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if r.Start(t.Context()) == nil || r.Check(t.Context()) == nil {
		t.Fatal("changed environment accepted")
	}
	if err := r.Stop(t.Context()); err != nil || !stopped {
		t.Fatal("cannot stop previous generation", err)
	}
}

func TestRuntimeRefusesWrongOwnerAndPorts(t *testing.T) {
	for _, edit := range []func(*replica){
		func(m *replica) { m.Config.Labels["com.docker.compose.project"] = "foreign" },
		func(m *replica) { m.Config.Labels["com.docker.compose.project.config_files"] = "other-generation" },
		func(m *replica) { m.Config.Labels["com.docker.compose.service"] = "db" },
		func(m *replica) { m.Config.Labels["com.docker.compose.container-number"] = "1" },
		func(m *replica) { m.HostConfig.PublishAllPorts = true },
		func(m *replica) { m.HostConfig.Privileged = true },
		func(m *replica) { m.HostConfig.NetworkMode = "host" },
	} {
		r, members := runtimeFixture(t)
		edit(&members[0])
		r.run = runtimeMock(t, r, &members, "")
		if r.Start(t.Context()) == nil || r.Check(t.Context()) == nil || r.Stop(t.Context()) == nil {
			t.Fatal("unsafe inventory accepted")
		}
	}
	r, members := runtimeFixture(t)
	for _, extra := range []string{`,"ports":[{"published":"3000"}]`, `,"network_mode":"host"`, `,"container_name":"fixed"`, `,"privileged":true`} {
		r.run = runtimeMock(t, r, &members, extra)
		if r.Start(t.Context()) == nil {
			t.Fatalf("accepted %s", extra)
		}
	}
	if _, err := NewRuntime(r.ref, "supabase-manager-sample", 1, 1); err == nil {
		t.Fatal("accepted standalone name")
	}
	ref := r.ref
	ref.Writer = nil
	if _, err := NewRuntime(ref, r.project, 1, 1); err == nil {
		t.Fatal("accepted standalone ref")
	}
}

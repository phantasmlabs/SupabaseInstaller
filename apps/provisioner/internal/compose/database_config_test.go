package compose

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type volumeExecutor struct {
	commands []string
	owner    string
	replies  map[string]string
	fail     string
}

func (e *volumeExecutor) Run(_ context.Context, command string, args, _ []string) ([]byte, error) {
	line := command + " " + strings.Join(args, " ")
	e.commands = append(e.commands, line)
	if e.fail != "" && strings.Contains(line, e.fail) {
		return nil, errors.New("docker unavailable")
	}
	for pattern, reply := range e.replies {
		if strings.Contains(line, pattern) {
			return []byte(reply), nil
		}
	}
	if strings.HasPrefix(line, "docker volume create ") {
		for _, arg := range args {
			if value, matched := strings.CutPrefix(arg, bootstrapOwnerLabel+"="); matched {
				e.owner = value
			}
		}
	}
	if strings.HasPrefix(line, "docker volume inspect ") {
		return []byte(e.owner + "\n"), nil
	}
	return nil, nil
}

func TestReserveDatabaseConfigRejectsForeignResources(t *testing.T) {
	for _, test := range []struct{ name, pattern, reply, fail string }{
		{"unlabelled volume", "name=supabase-manager-bee_db-config", "supabase-manager-bee_db-config\n", ""},
		{"labelled volume", "label=com.docker.compose.volume=db-config", "restore-backup\n", ""},
		{"prior container", "docker ps", "container\n", ""},
		{"docker unavailable", "", "", "volume ls"},
		{"existing volume won create race", "volume inspect", "unrelated\n", ""},
		{"cannot verify owner", "", "", "volume inspect"},
	} {
		t.Run(test.name, func(t *testing.T) {
			exec := &volumeExecutor{fail: test.fail}
			if test.pattern != "" {
				exec.replies = map[string]string{test.pattern: test.reply}
			}
			cleanup, err := NewRunner(exec).ReserveDatabaseConfig(context.Background(), ProjectRef{Slug: "bee"}, "p")
			if err == nil || cleanup != nil {
				t.Fatal("unverified reservation succeeded")
			}
			for _, cmd := range exec.commands {
				if strings.Contains(cmd, "volume rm") || (strings.Contains(cmd, "volume create") && !strings.Contains(test.pattern+test.fail, "volume inspect")) {
					t.Fatalf("unsafe command: %s", cmd)
				}
			}
		})
	}
}

func TestReserveDatabaseConfigChecksOwnershipAgainAtRemoval(t *testing.T) {
	for _, changed := range []bool{false, true} {
		exec := &volumeExecutor{replies: map[string]string{"name=supabase-manager-bee_db-config": "supabase-manager-bee_db-config-rehearsal\n"}}
		cleanup, err := NewRunner(exec).ReserveDatabaseConfig(context.Background(), ProjectRef{Slug: "bee"}, "p")
		if err != nil {
			t.Fatal(err)
		}
		if len(exec.owner) < 20 {
			t.Fatal("bootstrap owner missing")
		}
		if changed {
			exec.owner = "new-owner"
		}
		if err := cleanup(context.Background()); (err != nil) != changed {
			t.Fatalf("changed=%t, got %v", changed, err)
		}
		commands := strings.Join(exec.commands, "\n")
		if !strings.Contains(commands, "docker volume create --label com.docker.compose.project=supabase-manager-bee --label com.docker.compose.volume=db-config") ||
			strings.Count(commands, "docker volume inspect ") != 2 ||
			strings.Contains(commands, "docker volume rm supabase-manager-bee_db-config") == changed {
			t.Fatalf("changed=%t, commands=%s", changed, commands)
		}
	}
}

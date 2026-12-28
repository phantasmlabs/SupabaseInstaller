package compose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/dbidentity"
)

type bindingExecutor struct {
	volumeExecutor
	sql     string
	failSQL bool
}

func (e *bindingExecutor) RunInput(_ context.Context, command string, args, env []string, input []byte) ([]byte, error) {
	e.commands = append(e.commands, command+" "+strings.Join(args, " ")+" "+strings.Join(env, " "))
	e.sql = string(input)
	if e.failSQL {
		return input, errors.New(string(input))
	}
	return []byte("SBI_BOUND\n"), nil
}

func TestEnsureBackupIdentity(t *testing.T) {
	secret := strings.Repeat("test-only-jwt", 4)
	const labels = `{"com.docker.compose.project":"supabase-manager-bee","com.docker.compose.volume":"db-config","io.supabase-manager.project-id":"p"}`
	exec := &bindingExecutor{volumeExecutor: volumeExecutor{replies: map[string]string{"volume inspect": labels, "pg_control_system": "123"}}}
	runner := NewRunner(exec)
	ref := ProjectRef{Slug: "bee"}
	for _, tc := range []struct{ project, system, previous string }{
		{"other", "123", ""}, {"p", "123", "456"}, {"p", "123; SELECT 1", ""}, {"p", "0", ""},
	} {
		exec.replies["pg_control_system"] = tc.system
		if _, err := runner.EnsureBackupIdentity(t.Context(), ref, tc.project, secret, tc.previous); err == nil || exec.sql != "" {
			t.Fatal("attempted to bind an unverified project or database")
		}
	}
	exec.replies["pg_control_system"] = "123"
	id, err := runner.EnsureBackupIdentity(t.Context(), ref, "p", secret, "")
	if err != nil || id != "123" {
		t.Fatal("registration failed")
	}
	binding := dbidentity.Binding(secret, "p", "bee", id)
	if runner.InspectBackupIdentity(t.Context(), "pinned", "bee", "p", secret, "") == nil ||
		runner.InspectBackupIdentity(t.Context(), "pinned", "bee", "p", secret, id) != nil ||
		!strings.Contains(exec.sql, "SET TRANSACTION READ ONLY") || strings.Contains(exec.sql, "ALTER DATABASE") || strings.Contains(exec.sql, "LOCK TABLE") {
		t.Fatal("Installer inspection must be strictly read only and require prior enrollment")
	}
	commands := strings.Join(exec.commands, "\n")
	if strings.Contains(commands, secret) || strings.Contains(commands, binding) || strings.Contains(exec.sql, secret) || !strings.Contains(exec.sql, binding) {
		t.Fatal("unexpected credential transport")
	}
	exec.failSQL = true
	if _, err = runner.EnsureBackupIdentity(t.Context(), ref, "p", secret, id); err == nil || strings.Contains(err.Error(), binding) {
		t.Fatal("did not redact enrollment failure")
	}
}

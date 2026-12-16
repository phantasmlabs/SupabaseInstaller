package compose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func haProject() ProjectRef {
	return ProjectRef{Slug: "bee", Dir: "/projects/bee", Writer: &contracts.HAWriterEndpoint{Host: "write.example.test", Port: 6541}}
}

func checkHAQuery(t *testing.T, args []string) {
	t.Helper()
	text := strings.Join(args, " ")
	if !strings.Contains(text, "--project-name supabase-ha-app-bee exec -T ha-admin psql -X -w -v ON_ERROR_STOP=1 -U supabase_admin -h write.example.test -p 6541 -d dbname=postgres target_session_attrs=read-write connect_timeout=5") || containsArgument(args, "db") {
		t.Fatalf("unprotected HA query %q", text)
	}
}

func TestHAWriterAdmin(t *testing.T) {
	ctx, p := t.Context(), haProject()
	e := &sequenceExecutor{results: []executorResult{{}, {output: []byte("schema:auth:supabase_admin\nschema:graphql_public:supabase_admin\nfunction:auth.email:supabase_auth_admin\nfunction:auth.role:supabase_auth_admin\nfunction:auth.uid:supabase_auth_admin\n")}, {output: []byte("8\n")}}}
	r := NewRunner(e)
	if err := r.UpDatabase(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := r.VerifyDatabaseBootstrap(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n, err := r.StorageObjectCount(ctx, p); n != 8 || err != nil {
		t.Fatalf("count %d: %v", n, err)
	}
	if len(e.calls) != 3 || !strings.HasSuffix(strings.Join(e.calls[0], " "), "--project-name supabase-ha-app-bee up -d --no-deps --wait ha-admin") {
		t.Fatalf("calls %#v", e.calls)
	}
	for _, call := range e.calls[1:] {
		checkHAQuery(t, call)
	}
	input := &inputCaptureExecutor{}
	if err := NewRunner(input).SynchronizeDatabaseRolePasswords(ctx, p); err != nil {
		t.Fatal(err)
	}
	checkHAQuery(t, input.args)
	if !strings.HasSuffix(strings.Join(input.args, " "), " -1 -f -") || !strings.HasPrefix(string(input.input), "\\getenv service_password PGPASSWORD\n") || !strings.Contains(string(input.input), ":'service_password'") {
		t.Fatal("role synchronization must use the connected admin credential in a transaction")
	}
	for _, role := range internalDatabaseRoles {
		if !strings.Contains(string(input.input), "'"+role+"'") {
			t.Fatalf("omitted %s", role)
		}
	}
}

func TestHARejectsLocalDatabaseAndInvalidEndpoints(t *testing.T) {
	ctx, p := t.Context(), haProject()
	e := &sequenceExecutor{}
	r := NewRunner(e)
	_, reserveErr := r.ReserveDatabaseConfig(ctx, p, "server")
	_, logsErr := r.Logs(ctx, p, "db", 1)
	for _, err := range []error{reserveErr, logsErr, r.DeleteDatabaseConfig(ctx, p, "server"), r.UpSelected(ctx, p, "auth", "db"), r.UpServices(ctx, p, "db"), r.Restart(ctx, p, "db-config"), r.Recreate(ctx, p, "db"), r.RemoveStopped(ctx, p, "db"), r.RotateDatabasePassword(ctx, p, "old", "new")} {
		if !errors.Is(err, errLocalDatabase) {
			t.Fatalf("HA local action: %v", err)
		}
	}
	p.Writer.Host = "db"
	_, countErr := r.StorageObjectCount(ctx, p)
	for _, err := range []error{countErr, r.VerifyDatabaseBootstrap(ctx, p), r.SynchronizeDatabaseRolePasswords(ctx, p), r.UpDatabase(ctx, p), r.UpSelected(ctx, p, "auth"), r.DownRuntime(ctx, p)} {
		if !errors.Is(err, errInvalidWriter) {
			t.Fatalf("invalid endpoint: %v", err)
		}
	}
	if len(e.calls) != 0 {
		t.Fatalf("unexpected commands %v", e.calls)
	}
}

type haFailedExecutor struct{ sequenceExecutor }

func (e *haFailedExecutor) RunInput(ctx context.Context, cmd string, args, env []string, _ []byte) ([]byte, error) {
	return e.Run(ctx, cmd, args, env)
}

func TestHAWriterFailureNoLocalFallbackOrSecret(t *testing.T) {
	ctx, p := t.Context(), haProject()
	failed := executorResult{output: []byte("secret-sentinel"), err: errors.New("secret-sentinel")}
	e := &haFailedExecutor{sequenceExecutor{results: []executorResult{failed, failed, failed, failed, {output: []byte("schema:auth:secret-sentinel")}, failed}}}
	r := NewRunner(e)
	_, countErr := r.StorageObjectCount(ctx, p)
	for _, err := range []error{countErr, r.VerifyDatabaseBootstrap(ctx, p), r.UpDatabase(ctx, p), r.SynchronizeDatabaseRolePasswords(ctx, p), r.VerifyDatabaseBootstrap(ctx, p), r.DownRuntime(ctx, p)} {
		if err == nil || strings.Contains(err.Error(), "secret-sentinel") {
			t.Fatalf("unsafe error %v", err)
		}
	}
	if len(e.calls) != 6 {
		t.Fatalf("unexpected retries or fallback %v", e.calls)
	}
	for _, args := range e.calls {
		if containsArgument(args, "db") || containsArgument(args, "logs") || containsArgument(args, "--remove-orphans") {
			t.Fatalf("unexpected local operations %q", args)
		}
	}
}

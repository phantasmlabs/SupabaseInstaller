package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"supabase-manager/apps/provisioner/internal/redact"
	"supabase-manager/internal/contracts"
)

type ProjectRef struct {
	Slug        string
	Dir         string
	ComposeFile string
	EnvFile     string
	// Writer is provided only by the cluster renderer. A malformed endpoint
	// must never fall back to a local database.
	Writer *contracts.HAWriterEndpoint
}

func (p ProjectRef) composeName() string {
	if p.Writer != nil {
		return "supabase-ha-app-" + p.Slug
	}
	return "supabase-manager-" + p.Slug
}

var errLocalDatabase = errors.New("local database operation is unavailable for HA applications")
var errInvalidWriter = errors.New("invalid HA writer endpoint")

type Executor interface {
	Run(ctx context.Context, command string, args, env []string) ([]byte, error)
}
type InputExecutor interface {
	RunInput(context.Context, string, []string, []string, []byte) ([]byte, error)
}

type OSExecutor struct{}

func (OSExecutor) RunInput(ctx context.Context, command string, args, env []string, input []byte) ([]byte, error) {
	process := exec.CommandContext(ctx, command, args...)
	process.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	process.Stdin = bytes.NewReader(input)
	return commandOutput(process)
}

func (OSExecutor) Run(ctx context.Context, command string, args, env []string) ([]byte, error) {
	process := exec.CommandContext(ctx, command, args...)
	process.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	output, err := commandOutput(process)
	if err != nil {
		return output, fmt.Errorf("%s failed: %w", command, err)
	}
	return output, nil
}

// Successful commands return machine-readable stdout (IDs, JSON, SQL rows).
// Compose and psql can warn on stderr even when the command succeeds.
func commandOutput(process *exec.Cmd) ([]byte, error) {
	output, err := process.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		output = append(output, exit.Stderr...)
	}
	return output, err
}

type Runner struct {
	executor Executor
}

var internalDatabaseRoles = []string{
	"authenticator",
	"pgbouncer",
	"supabase_auth_admin",
	"supabase_functions_admin",
	"supabase_storage_admin",
}

// requiredBootstrapObjects are produced by the pinned official PostgreSQL
// image during its one-time initialization. Auth and PostgREST must never be
// started against a database that does not satisfy this contract: GoTrue
// migrations cannot replace functions owned by another role, and PostgREST
// cannot load graphql_public when its schema is missing.
var requiredBootstrapObjects = map[string]string{
	"schema:auth":           "supabase_admin",
	"schema:graphql_public": "supabase_admin",
	"function:auth.email":   "supabase_auth_admin",
	"function:auth.role":    "supabase_auth_admin",
	"function:auth.uid":     "supabase_auth_admin",
}

// RotateDatabasePassword changes the database credential for every internal
// service role, not only postgres. Auth, Storage, REST and Supavisor all use
// POSTGRES_PASSWORD, so leaving their roles on the old credential makes a
// seemingly successful rotation break the runtime on its next restart.
func (r *Runner) RotateDatabasePassword(ctx context.Context, project ProjectRef, oldPassword, newPassword string) error {
	// A single application node cannot coordinate a cluster-wide rotation.
	if project.Writer != nil {
		return errLocalDatabase
	}
	if oldPassword == "" || newPassword == "" {
		return fmt.Errorf("database password values are required")
	}
	_ = oldPassword // local postgres socket authentication is used; never put secrets in argv
	return r.setInternalDatabaseRolePasswords(ctx, project, newPassword)
}

// SynchronizeDatabaseRolePasswords makes database startup deterministic. The
// upstream PostgreSQL image creates internal roles during its own bootstrap,
// but an init-script-only password change can be skipped by a partial or
// previously failed bootstrap. Once db is healthy, set every service role from
// the rendered runtime environment before any dependent service is started.
func (r *Runner) SynchronizeDatabaseRolePasswords(ctx context.Context, project ProjectRef) error {
	if project.Writer != nil {
		// Use the credential actually authenticated by libpq. Never send
		// the password over the command line or interpolate it into SQL.
		args, err := r.psqlArgs(project)
		if err != nil {
			return err
		}
		statement := `\getenv service_password PGPASSWORD
` + rolePasswordSQL(":'service_password'")
		return r.runPasswordSQL(ctx, append(args, "-1", "-f", "-"), statement)
	}
	password, err := requiredDotEnvValue(project.EnvFile, "POSTGRES_PASSWORD")
	if err != nil {
		return err
	}
	return r.setInternalDatabaseRolePasswords(ctx, project, password)
}

// Pin every connection to a writable server, including read-only inspections.
// A separate health check could become stale during a primary change.
func (r *Runner) psqlArgs(project ProjectRef) ([]string, error) {
	args := append(r.baseArgs(project), "exec", "-T")
	if project.Writer == nil {
		return append(args, "db", "psql", "-v", "ON_ERROR_STOP=1", "-U", "supabase_admin", "-d", "postgres"), nil
	}
	w := *project.Writer
	if !w.Valid() {
		return nil, errInvalidWriter
	}
	return append(args, "ha-admin", "psql", "-X", "-w", "-v", "ON_ERROR_STOP=1", "-U", "supabase_admin", "-h", w.Host, "-p", strconv.Itoa(w.Port), "-d", "dbname=postgres target_session_attrs=read-write connect_timeout=5"), nil
}

func (r *Runner) databaseQuery(ctx context.Context, project ProjectRef, query string) ([]byte, error) {
	args, err := r.psqlArgs(project)
	if err != nil {
		return nil, err
	}
	output, err := r.executor.Run(ctx, "docker", append(args, "-At", "-c", query), nil)
	if err != nil && project.Writer != nil {
		return nil, errors.New("HA writer query failed")
	}
	return output, err
}

// VerifyDatabaseBootstrap verifies the authoritative result of the pinned
// PostgreSQL image's initial migration sequence. It deliberately performs no
// repair: an incomplete bootstrap is unsafe to continue from and must be
// discarded by the revision-zero rollback path before Retry starts it fresh.
func (r *Runner) VerifyDatabaseBootstrap(ctx context.Context, project ProjectRef) error {
	query := `
SELECT 'schema:' || nspname || ':' || pg_get_userbyid(nspowner)
FROM pg_namespace
WHERE nspname IN ('auth', 'graphql_public')
UNION ALL
SELECT 'function:auth.' || proname || ':' || pg_get_userbyid(proowner)
FROM pg_proc p
JOIN pg_namespace n ON n.oid = p.pronamespace
WHERE n.nspname = 'auth'
  AND p.proname IN ('uid', 'role', 'email')
  AND pg_get_function_identity_arguments(p.oid) = '';
`
	output, err := r.databaseQuery(ctx, project, query)
	if err != nil {
		return fmt.Errorf("inspect official database bootstrap: %w", err)
	}
	actual := make(map[string]string, len(requiredBootstrapObjects))
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			continue
		}
		key := parts[0] + ":" + parts[1]
		actual[key] = parts[2]
	}
	violations := make([]string, 0)
	for key, owner := range requiredBootstrapObjects {
		if actual[key] != owner {
			violations = append(violations, fmt.Sprintf("%s owner=%q want %q", key, actual[key], owner))
		}
	}
	if len(violations) > 0 {
		if project.Writer != nil {
			return errors.New("HA writer bootstrap is incomplete")
		}
		sort.Strings(violations)
		bootstrapErr := fmt.Errorf("official PostgreSQL bootstrap is incomplete: %s", strings.Join(violations, "; "))
		// The database is still running at this point. Capture its initialization
		// tail before Reconcile rolls back the failed revision-zero runtime; this
		// preserves the precise official init-script failure rather than leaving
		// operators with only its downstream missing-object symptoms.
		if logs, logErr := r.Logs(ctx, project, "db", 240); logErr == nil {
			if detail := boundedComposeDetail(logs); detail != "" {
				return fmt.Errorf("%w; db logs=%s", bootstrapErr, detail)
			}
		}
		return bootstrapErr
	}
	return nil
}

func (r *Runner) setInternalDatabaseRolePasswords(ctx context.Context, project ProjectRef, password string) error {
	if password == "" {
		return fmt.Errorf("database password is required")
	}
	// In the official PG17 image `postgres` intentionally is not a superuser.
	// The protected Supabase service roles can only be changed by
	// `supabase_admin` over the local container socket.
	if project.Writer != nil {
		return errLocalDatabase
	}
	args, err := r.psqlArgs(project)
	if err != nil {
		return err
	}
	return r.runPasswordSQL(ctx, args, internalRolePasswordStatement(password))
}

func (r *Runner) runPasswordSQL(ctx context.Context, args []string, statement string) error {
	if inputRunner, ok := r.executor.(InputExecutor); ok {
		if output, err := inputRunner.RunInput(ctx, "docker", args, nil, []byte(statement)); err != nil {
			return fmt.Errorf("database role password synchronization failed; output length=%d", len(output))
		}
		return nil
	}
	return errors.New("secure database password input is unavailable")
}

func internalRolePasswordStatement(password string) string {
	quotedPassword := "'" + strings.ReplaceAll(password, "'", "''") + "'"
	return rolePasswordSQL(quotedPassword)
}

func rolePasswordSQL(quotedPassword string) string {
	roles := make([]string, 0, len(internalDatabaseRoles))
	for _, role := range internalDatabaseRoles {
		roles = append(roles, "'"+strings.ReplaceAll(role, "'", "''")+"'")
	}
	return "SELECT format('ALTER ROLE %I WITH PASSWORD %L;', rolname, " + quotedPassword + ")\n" +
		"FROM pg_roles\n" +
		"WHERE rolname IN (" + strings.Join(roles, ", ") + ")\n" +
		"\\gexec\n"
}

func requiredDotEnvValue(path, key string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("runtime environment file is required to synchronize database roles")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read runtime environment for database role synchronization: %w", err)
	}
	for _, line := range strings.Split(string(contents), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(name) != key {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "\"") {
			unquoted, unquoteErr := strconv.Unquote(value)
			if unquoteErr != nil {
				return "", fmt.Errorf("parse %s in runtime environment: %w", key, unquoteErr)
			}
			value = unquoted
		}
		if value == "" {
			return "", fmt.Errorf("%s is empty in runtime environment", key)
		}
		return value, nil
	}
	return "", fmt.Errorf("%s is missing from runtime environment", key)
}

// composeServices is the closed set emitted by the pinned renderer. Reconcile
// never accepts arbitrary compose arguments from a request.
var composeServices = map[string]struct{}{
	"db": {}, "api-gw": {}, "envoy": {}, "kong": {}, "auth": {}, "auth-templates": {}, "rest": {}, "meta": {},
	"studio": {}, "realtime": {}, "storage": {}, "imgproxy": {}, "functions": {},
	"function-log-collector": {},
	"supavisor":              {}, "db-config": {}, "analytics": {}, "logflare": {}, "vector": {}, "deno-cache": {}, "caddy": {},
}

func NewRunner(executor Executor) *Runner {
	return &Runner{executor: executor}
}

func (r *Runner) Pull(ctx context.Context, project ProjectRef) error {
	return r.run(ctx, project, "pull")
}

func (r *Runner) ClearFunctionLogs(ctx context.Context, project ProjectRef) (contracts.FunctionLogCleanupResult, error) {
	args := append(r.baseArgs(project), "exec", "-T", "function-log-collector",
		"wget", "-qO-", "--no-proxy", "--timeout=50", "--tries=1", "--max-redirect=0", "--post-data=cleanup",
		"http://127.0.0.1:8081/internal/v1/cleanup")
	output, err := r.executor.Run(ctx, "docker", args, nil)
	if err != nil {
		return contracts.FunctionLogCleanupResult{}, fmt.Errorf("call function log collector: %w", err)
	}
	var result contracts.FunctionLogCleanupResult
	if err := json.Unmarshal(output, &result); err != nil {
		return contracts.FunctionLogCleanupResult{}, errors.New("invalid function log cleanup response")
	}
	return result, nil
}

func (r *Runner) UpDatabase(ctx context.Context, project ProjectRef) error {
	if project.Writer != nil {
		return r.run(ctx, project, "up", "-d", "--no-deps", "--wait", "ha-admin")
	}
	if err := r.run(ctx, project, "up", "-d", "--wait", "db"); err != nil {
		// A failed `up --wait db` leaves the database container available just
		// long enough to inspect it. Reconcile removes that candidate during
		// rollback, so preserve its redacted tail in the durable operation error.
		logs, logErr := r.Logs(ctx, project, "db", 120)
		if logErr != nil {
			return err
		}
		if detail := boundedComposeDetail(logs); detail != "" {
			return fmt.Errorf("%w; db logs=%s", err, detail)
		}
		return err
	}
	return nil
}

// StorageObjectCount reads the number of objects from the target project's
// database using a fixed query and argument vector. Any unavailable or
// malformed result fails closed so a storage location cannot be changed
// without positively establishing that it is empty.
func (r *Runner) StorageObjectCount(ctx context.Context, project ProjectRef) (int64, error) {
	output, err := r.databaseQuery(ctx, project, "SELECT count(*) FROM storage.objects;")
	if err != nil {
		return 0, fmt.Errorf("inspect storage object count: %w", err)
	}
	value := strings.TrimSpace(string(output))
	if value == "" || strings.ContainsAny(value, " \t\r\n") {
		return 0, fmt.Errorf("inspect storage object count: malformed output")
	}
	count, err := strconv.ParseInt(value, 10, 64)
	if err != nil || count < 0 {
		return 0, fmt.Errorf("inspect storage object count: malformed output")
	}
	return count, nil
}

func (r *Runner) UpServices(ctx context.Context, project ProjectRef, services ...string) error {
	if project.Writer != nil {
		if len(services) == 0 {
			return errors.New("explicit HA application services required")
		}
		if err := project.validateServices(services); err != nil {
			return err
		}
	}
	args := append([]string{"up", "-d", "--wait"}, services...)
	return r.run(ctx, project, args...)
}

func (r *Runner) Stop(ctx context.Context, project ProjectRef) error {
	return r.run(ctx, project, "stop")
}

func (r *Runner) Restart(ctx context.Context, project ProjectRef, services ...string) error {
	if project.Writer != nil {
		if len(services) == 0 {
			return errors.New("explicit HA application services required")
		}
		if err := project.validateServices(services); err != nil {
			return err
		}
	}
	args := append([]string{"restart"}, services...)
	return r.run(ctx, project, args...)
}

func (r *Runner) Recreate(ctx context.Context, project ProjectRef, services ...string) error {
	if err := project.validateServices(services); err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}
	args := append([]string{"up", "-d", "--force-recreate", "--remove-orphans", "--no-deps"}, services...)
	return r.run(ctx, project, args...)
}

// RecreateRuntime re-applies the complete rendered Compose project, including
// helper services that do not map to a user-facing configuration toggle.
// It deliberately has no volume-removal flag.
func (r *Runner) RecreateRuntime(ctx context.Context, project ProjectRef) error {
	return r.run(ctx, project, "up", "-d", "--force-recreate", "--remove-orphans")
}

// Validate validates a candidate Compose model without changing containers.
func (r *Runner) Validate(ctx context.Context, project ProjectRef) error {
	return r.run(ctx, project, "config", "--quiet")
}

// UpSelected starts only renderer-selected services.
func (r *Runner) UpSelected(ctx context.Context, project ProjectRef, services ...string) error {
	if err := project.validateServices(services); err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}
	args := append([]string{"up", "-d", "--remove-orphans"}, services...)
	return r.run(ctx, project, args...)
}

// RemoveStopped removes disabled containers while preserving all volumes.
func (r *Runner) RemoveStopped(ctx context.Context, project ProjectRef, services ...string) error {
	if err := project.validateServices(services); err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}
	args := append([]string{"rm", "-s", "-f"}, services...)
	return r.run(ctx, project, args...)
}

func (r *Runner) DownRuntime(ctx context.Context, project ProjectRef) error {
	if project.Writer != nil {
		// A failed application shutdown must not trigger label-based cleanup.
		return r.run(ctx, project, "down")
	}
	if err := r.run(ctx, project, "down", "--remove-orphans"); err == nil {
		return nil
	} else if fallbackErr := r.removeProjectResources(ctx, project); fallbackErr == nil {
		// Compose can fail before it evaluates the project (for example, when a
		// generated env_file is missing). The scoped label cleanup still removes
		// only this project's containers and networks, allowing a force delete to
		// finish without touching another Compose project.
		return nil
	} else {
		return fmt.Errorf("%w; server-scoped cleanup failed: %v", err, fallbackErr)
	}
}

func (r *Runner) RemoveTemporary(ctx context.Context, project ProjectRef) error {
	return r.DownRuntime(ctx, project)
}

func (r *Runner) Logs(ctx context.Context, project ProjectRef, service string, lines int) ([]byte, error) {
	if project.Writer != nil {
		if !project.Writer.Valid() {
			return nil, errInvalidWriter
		}
		if service != "" {
			if err := project.validateServices([]string{service}); err != nil {
				return nil, err
			}
		}
	}
	args := r.baseArgs(project)
	args = append(args, "logs", "--no-color", "--tail", fmt.Sprintf("%d", lines))
	if service != "" {
		args = append(args, service)
	}
	return r.executor.Run(ctx, "docker", args, nil)
}

func (r *Runner) run(ctx context.Context, project ProjectRef, action ...string) error {
	if project.Writer != nil && !project.Writer.Valid() {
		return errInvalidWriter
	}
	args := append(r.baseArgs(project), action...)
	output, err := r.executor.Run(ctx, "docker", args, nil)
	if err != nil {
		if project.Writer != nil {
			return errors.New("HA application Compose action failed")
		}
		detail := boundedComposeDetail(output)
		if detail != "" {
			return fmt.Errorf("compose action failed: %w; output=%s", err, detail)
		}
		return fmt.Errorf("compose action failed: %w", err)
	}
	return nil
}

func boundedComposeDetail(output []byte) string {
	detail := redact.New(nil).String(strings.TrimSpace(string(output)))
	if len(detail) > 4096 {
		// Compose prints image pull progress before its actionable error. Keep
		// the tail so the registry, manifest, or daemon failure survives the
		// bounded operation error and reaches the Manager audit log.
		return "…" + detail[len(detail)-4096:]
	}
	return detail
}

func (r *Runner) removeProjectResources(ctx context.Context, project ProjectRef) error {
	projectName := "supabase-manager-" + project.Slug
	filter := "label=com.docker.compose.project=" + projectName
	output, err := r.executor.Run(ctx, "docker", []string{"ps", "-aq", "--filter", filter}, nil)
	if err != nil {
		return fmt.Errorf("list server containers: %w", err)
	}
	containerIDs := strings.Fields(string(output))
	if len(containerIDs) > 0 {
		args := append([]string{"rm", "-f"}, containerIDs...)
		if _, err := r.executor.Run(ctx, "docker", args, nil); err != nil {
			return fmt.Errorf("remove server containers: %w", err)
		}
	}

	networkOutput, err := r.executor.Run(ctx, "docker", []string{"network", "ls", "-q", "--filter", filter}, nil)
	if err != nil {
		return fmt.Errorf("list server networks: %w", err)
	}
	networkIDs := strings.Fields(string(networkOutput))
	if len(networkIDs) > 0 {
		args := append([]string{"network", "rm"}, networkIDs...)
		if _, err := r.executor.Run(ctx, "docker", args, nil); err != nil {
			return fmt.Errorf("remove server networks: %w", err)
		}
	}
	return nil
}

func (r *Runner) baseArgs(project ProjectRef) []string {
	composeFile := project.ComposeFile
	if composeFile == "" {
		composeFile = filepath.Join(project.Dir, "docker-compose.yml")
	}
	args := []string{"compose", "--file", composeFile}
	if project.EnvFile != "" {
		args = append(args, "--env-file", project.EnvFile)
	}
	return append(args, "--project-directory", project.Dir, "--project-name", project.composeName())
}

func (p ProjectRef) validateServices(services []string) error {
	for _, service := range services {
		if p.Writer != nil {
			switch service {
			case "db", "db-config":
				return errLocalDatabase
			case "ha-admin":
				continue
			}
		}
		if _, ok := composeServices[service]; !ok {
			return fmt.Errorf("unsupported compose service %q", service)
		}
	}
	return nil
}

// CheckStorageRLS only observes policy state. Storage's new startup migration
// can change access for a project that intentionally disabled row security.
func (r *Runner) CheckStorageRLS(ctx context.Context, project ProjectRef) error {
	out, err := r.databaseQuery(ctx, project, "SELECT NOT EXISTS (SELECT FROM pg_tables WHERE schemaname='storage' AND NOT rowsecurity)")
	if err != nil || strings.TrimSpace(string(out)) != "t" {
		return errors.New("Storage RLS disabled or unverifiable; review policies before runtime upgrade")
	}
	return nil
}

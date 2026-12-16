package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

func databaseTestRoot(t *testing.T) (*projectfs.Root, string) {
	t.Helper()
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, filepath.Join(root.BasePath(), "bee", "volumes", "db", "data", "PG_VERSION")
}

func TestInitialMountsCannotRedirectToRestoreData(t *testing.T) {
	const standard = `volumes:
  db-config:
services:
  db:
    volumes:
      - ./volumes/db/data:/var/lib/postgresql/data:Z
      - db-config:/etc/postgresql-custom
`
	if err := checkInitialDatabaseMounts(standard); err != nil {
		t.Fatal(err)
	}
	for _, altered := range []string{
		strings.Replace(standard, "db-config:", "db-config: {name: restore-config}", 1),
		strings.Replace(standard, "db-config:", "db-config: {external: true}", 1),
		strings.Replace(standard, "./volumes/db/data", "/restored/data", 1),
		strings.Replace(standard, "db-config:/etc", "other-config:/etc", 1),
		standard + "      - /restored/wal:/var/lib/postgresql/data/pg_wal\n",
		standard + "      - /restored/data:/var/lib/postgresql/data\n",
		standard + "    environment: {PGDATA: /restored/data}\n",
	} {
		if err := checkInitialDatabaseMounts(altered); err == nil {
			t.Fatalf("accepted redirected database:\n%s", altered)
		}
	}
}

func TestReconcileRejectsRecoveryBeforeAnySideEffect(t *testing.T) {
	for _, mode := range []contracts.InitializationMode{
		contracts.InitializationRestore, contracts.InitializationStandbyClone, contracts.InitializationRejoin, "unknown",
	} {
		t.Run(string(mode), func(t *testing.T) {
			root, _ := databaseTestRoot(t)
			runner := &fakeReconcileRunner{}
			backend := NewBackend(root, runner, &sequenceInspector{})
			templates := &refreshFallbackTemplateSource{}
			backend.templates = templates
			request := reconcileRequest(baseConfig(), 0, 1)
			request.InitializationMode, request.Fence, request.PullImages = mode, 42, true
			for range 2 {
				if result, err := backend.Reconcile(context.Background(), request); err == nil || !strings.Contains(err.Error(), "initialization mode") || result.RuntimeChanged {
					t.Fatalf("result=%#v, err=%v", result, err)
				}
			}
			if entries, err := os.ReadDir(root.BasePath()); err != nil || len(entries) != 0 {
				t.Fatalf("project or lock created: %v, err=%v", entries, err)
			}
			if len(templates.calls) != 0 || len(runner.calls) != 0 || runner.validated != 0 || runner.pulled != 0 {
				t.Fatalf("unsupported workflow touched templates or docker: %#v", runner)
			}
		})
	}
}

func TestReconcileNeverAdoptsUnknownPGDATA(t *testing.T) {
	for _, mode := range []contracts.InitializationMode{"", contracts.InitializationFresh} {
		root, version := databaseTestRoot(t)
		if err := os.MkdirAll(filepath.Dir(version), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(version, []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &fakeReconcileRunner{}
		backend := NewBackend(root, runner, &sequenceInspector{})
		request := reconcileRequest(baseConfig(), 0, 1)
		request.InitializationMode = mode
		for range 2 {
			if result, err := backend.Reconcile(context.Background(), request); err == nil || result.RuntimeChanged {
				t.Fatalf("adopted unknown PGDATA, mode=%q, result=%#v, err=%v", mode, result, err)
			}
			request.IdempotencyKey += "-retry"
		}
		if got := string(mustReadRuntime(t, version)); got != "original" || len(runner.calls) != 0 || runner.validated != 0 {
			t.Fatalf("unowned data or runtime touched: %q, %#v", got, runner)
		}
	}
}

func TestFreshRollbackAndRetryAfterFirstInstallFailure(t *testing.T) {
	for _, stage := range []string{"bootstrap", "publication"} {
		t.Run(stage, func(t *testing.T) {
			root, version := databaseTestRoot(t)
			runner := &fakeReconcileRunner{onUpDatabase: func() error {
				return os.WriteFile(version, []byte("17"), 0o600)
			}}
			backend := NewBackend(root, runner, &sequenceInspector{})
			request := reconcileRequest(baseConfig(), 0, 1)
			request.InitializationMode = contracts.InitializationFresh
			if stage == "bootstrap" {
				runner.bootstrapError = errors.New("interrupted first initialization")
			} else {
				root.SetMetadataWriteHookForTest(func(string, projectfs.Metadata) error {
					return errors.New("unable to publish metadata")
				})
			}
			if result, err := backend.Reconcile(context.Background(), request); err == nil || !result.RolledBack {
				t.Fatalf("expected confirmed rollback: %#v, %v", result, err)
			}
			if _, err := os.Lstat(filepath.Dir(version)); !errors.Is(err, os.ErrNotExist) || !contains(runner.calls, "release-db-config") {
				t.Fatalf("owned partial state not cleaned up: %v, calls=%v", err, runner.calls)
			}
			root.SetMetadataWriteHookForTest(nil)
			runner.calls, runner.bootstrapError = nil, nil
			request.IdempotencyKey += "-retry"
			if _, err := backend.Reconcile(context.Background(), request); err != nil {
				t.Fatalf("retry failed: %v", errors.Unwrap(err))
			}
			if got := string(mustReadRuntime(t, version)); got != "17" || contains(runner.calls, "release-db-config") || contains(runner.calls, "delete-db-config") {
				t.Fatalf("retried database changed: %q, calls=%v", got, runner.calls)
			}
		})
	}
}

type initialVolumeRunner struct {
	fakeReconcileRunner
	reserveErr, releaseErr error
	onReserve              func() error
}

func (r *initialVolumeRunner) ReserveDatabaseConfig(context.Context, compose.ProjectRef, string) (func(context.Context) error, error) {
	r.calls = append(r.calls, "reserve-db-config")
	if r.reserveErr != nil {
		return nil, r.reserveErr
	}
	if r.onReserve != nil {
		if err := r.onReserve(); err != nil {
			return nil, err
		}
	}
	return func(context.Context) error {
		r.calls = append(r.calls, "release-db-config")
		return r.releaseErr
	}, nil
}

func TestFreshRollbackRetainsDataWhenCleanupIsUnsafe(t *testing.T) {
	for _, stage := range []string{"shutdown", "volume identity", "directory identity", "restore before startup"} {
		t.Run(stage, func(t *testing.T) {
			root, version := databaseTestRoot(t)
			runner := &initialVolumeRunner{}
			writeVersion := func() error { return os.WriteFile(version, []byte("preserve"), 0o600) }
			runner.onUpDatabase = writeVersion
			runner.bootstrapError = errors.New("bootstrap interrupted")
			switch stage {
			case "shutdown":
				runner.downError = errors.New("database still running")
			case "volume identity":
				runner.releaseErr = errors.New("db-config changed")
			case "directory identity":
				runner.onUpDatabase = func() error {
					data := filepath.Dir(version)
					if err := os.Rename(data, data+".previous"); err != nil {
						return err
					}
					if err := os.Mkdir(data, 0o700); err != nil {
						return err
					}
					return writeVersion()
				}
			case "restore before startup":
				runner.onReserve = writeVersion
			}
			backend := NewBackend(root, runner, &sequenceInspector{})
			request := reconcileRequest(baseConfig(), 0, 1)
			if result, err := backend.Reconcile(context.Background(), request); err == nil || result.RolledBack {
				t.Fatalf("unexpected rollback result: %#v, %v", result, err)
			}
			if (stage == "shutdown" || stage == "directory identity") && contains(runner.calls, "release-db-config") {
				t.Fatalf("released volume after unsafe shutdown or substitution: %v", runner.calls)
			}
			if stage == "restore before startup" && contains(runner.calls, "db") {
				t.Fatalf("started database with foreign contents: %v", runner.calls)
			}
			runner.calls = nil
			request.IdempotencyKey += "-new-operation"
			if _, err := backend.Reconcile(context.Background(), request); err == nil || len(runner.calls) != 0 {
				t.Fatalf("retried on uncertain data: %v, calls=%v", err, runner.calls)
			}
			if got := string(mustReadRuntime(t, version)); got != "preserve" {
				t.Fatalf("data changed after retry: %q", got)
			}
		})
	}
}

func TestFreshRejectsPreexistingOrUnverifiableConfigBeforePublish(t *testing.T) {
	for _, unsupported := range []bool{false, true} {
		root, version := databaseTestRoot(t)
		runner := &initialVolumeRunner{reserveErr: errors.New("pre-existing db-config")}
		var lifecycle LifecycleRunner = runner
		if unsupported {
			lifecycle = struct{ LifecycleRunner }{runner}
		}
		backend := NewBackend(root, lifecycle, &sequenceInspector{})
		request := reconcileRequest(baseConfig(), 0, 1)
		if result, err := backend.Reconcile(context.Background(), request); err == nil || result.RuntimeChanged {
			t.Fatalf("unsupported=%v, result=%#v, err=%v", unsupported, result, err)
		}
		if _, err := os.Lstat(filepath.Dir(version)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("PGDATA reservation left behind: %v", err)
		}
		if len(runner.calls) > 1 || len(runner.calls) == 1 && runner.calls[0] != "reserve-db-config" {
			t.Fatalf("unexpected mutation: %v", runner.calls)
		}
	}
}

func TestPublishedDatabaseSurvivesExplicitInitializationAndUpdateRollback(t *testing.T) {
	root, version := databaseTestRoot(t)
	runner := &fakeReconcileRunner{onUpDatabase: func() error {
		return os.WriteFile(version, []byte("in-use"), 0o600)
	}}
	inspector := &sequenceInspector{}
	backend := NewBackend(root, runner, inspector)
	request := reconcileRequest(baseConfig(), 0, 1)
	if _, err := backend.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	request.InitializationMode = contracts.InitializationRestore
	if _, err := backend.Reconcile(context.Background(), request); err == nil {
		t.Fatal("recovery replayed an existing successful operation")
	}
	request.InitializationMode = contracts.InitializationFresh
	request.IdempotencyKey += "-new"
	if _, err := backend.Reconcile(context.Background(), request); err == nil || len(runner.calls) != 0 {
		t.Fatalf("reinitialized a published project: %v, %v", err, runner.calls)
	}
	// Missing service metadata used to select the destructive rollback path.
	if _, err := root.UpdateMetadata("bee", func(m *projectfs.Metadata) error {
		m.EnabledServices = nil
		m.Configuration.Services = contracts.Services{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	inspector.reports = []health.Report{{Health: contracts.HealthUnhealthy}}
	if _, err := backend.Reconcile(context.Background(), reconcileRequest(baseConfig(), 1, 2)); err == nil {
		t.Fatal("expected update rollback")
	}
	if got := string(mustReadRuntime(t, version)); got != "in-use" {
		t.Fatalf("published data changed: %q", got)
	}
	for _, call := range []string{"down", "reserve-db-config", "delete-db-config", "release-db-config", "db"} {
		if contains(runner.calls, call) {
			t.Fatalf("unexpected %s during update rollback: %v", call, runner.calls)
		}
	}
}

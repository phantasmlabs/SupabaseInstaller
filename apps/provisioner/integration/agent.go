//go:build integration

// Package integration hosts the real Agent routes and runtime for the
// Manager integration tests. Only Docker, Nginx and the release download
// are replaced. Project metadata, templates and function releases are real.
package integration

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"supabase-manager/apps/provisioner/internal/dbbackup"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/runtime"
	"supabase-manager/apps/provisioner/internal/server"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
)

type Agent struct {
	Handler http.Handler
	Root    string
	Calls   atomic.Int64
	Stages  atomic.Int64
}

func New(t *testing.T, node string, generation int64, managed bool) *Agent {
	t.Helper()
	a := &Agent{Root: t.TempDir()}
	fs, err := projectfs.New(a.Root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	files := map[string][]byte{}
	template := filepath.Join("..", "..", "..", "..", "internal", "templates", "self-hosted-v0.8.0")
	err = filepath.WalkDir(template, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(template, path)
		files[filepath.ToSlash(rel)] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := runtime.NewBackend(fs, a, a)
	backend.SetProvisionerImageRef("test-provisioner:local")
	backend.UseIntegrationTemplate(officialtemplate.Snapshot{Ref: "self-hosted/v0.8.0", SHA256: fmt.Sprintf("%x", sha256.Sum256(files["docker-compose.yml"])), Files: files})
	var repo *dbbackup.Repository
	if managed {
		dir, key := t.TempDir(), filepath.Join(t.TempDir(), "key")
		if os.Chmod(dir, 0700) != nil || os.WriteFile(key, []byte(strings.Repeat("12", 32)), 0600) != nil {
			t.Fatal("backup fixture")
		}
		repo, err = dbbackup.Open(dir, key, backupEngine{})
		if err != nil {
			t.Fatal(err)
		}
	}
	projects := server.NewNodeRuntime(server.Options{Backups: repo, ProjectFS: fs, Backend: backend, CertificateStager: a}, node, managed)
	a.Handler = nodeapi.NewAgentHandler(node, generation, a, a.Root, projects, managed)
	return a
}
func (a *Agent) StageCertificate(_ context.Context, r contracts.StageManagedTLSRequest) (contracts.StageManagedTLSResponse, error) {
	a.Stages.Add(1)
	cfg, err := contracts.ManagedTLSPaths(r.CertificateName, "https://"+r.BaseDomain)
	return contracts.StageManagedTLSResponse{ManagedTLSConfig: cfg, Created: true}, err
}
func (a *Agent) HostResources(context.Context, string) (contracts.HostResources, error) {
	return contracts.HostResources{CPUCores: 4, CPUPercent: 25, CollectedAt: time.Now(),
		MemoryTotalBytes: 8 << 30, MemoryUsedBytes: 2 << 30,
		DiskTotalBytes: 100 << 30, DiskUsedBytes: 20 << 30}, nil
}
func (a *Agent) HostPortAvailable(context.Context, int) (bool, error) { return true, nil }
func (a *Agent) Project(context.Context, health.ProjectRef) (health.Report, error) {
	a.Calls.Add(1)
	return health.Report{Health: contracts.HealthHealthy, CheckedAt: time.Now()}, nil
}
func (a *Agent) StorageObjectCount(context.Context, compose.ProjectRef) (int64, error) { return 0, nil }
func (a *Agent) WorkspaceContainers(context.Context, compose.ProjectRef) (map[string]compose.WorkspaceContainer, error) {
	return map[string]compose.WorkspaceContainer{}, nil
}
func (a *Agent) RecycleWorkspaceContainers(context.Context, compose.ProjectRef, map[string]compose.WorkspaceContainer) (int, error) {
	return 0, nil
}
func (a *Agent) ClearDenoCache(context.Context, compose.ProjectRef, string, compose.WorkspaceContainer) (bool, error) {
	return true, nil
}
func (a *Agent) Pull(context.Context, compose.ProjectRef) error       { a.Calls.Add(1); return nil }
func (a *Agent) UpDatabase(context.Context, compose.ProjectRef) error { a.Calls.Add(1); return nil }
func (a *Agent) VerifyDatabaseBootstrap(context.Context, compose.ProjectRef) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) SynchronizeDatabaseRolePasswords(context.Context, compose.ProjectRef) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) DeleteDatabaseConfig(context.Context, compose.ProjectRef, string) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) ReserveDatabaseConfig(context.Context, compose.ProjectRef, string) (func(context.Context) error, error) {
	return func(context.Context) error { return nil }, nil
}
func (a *Agent) Stop(context.Context, compose.ProjectRef) error        { a.Calls.Add(1); return nil }
func (a *Agent) DownRuntime(context.Context, compose.ProjectRef) error { a.Calls.Add(1); return nil }
func (a *Agent) Validate(context.Context, compose.ProjectRef) error    { a.Calls.Add(1); return nil }
func (a *Agent) RecreateRuntime(context.Context, compose.ProjectRef) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) UpServices(context.Context, compose.ProjectRef, ...string) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) Restart(context.Context, compose.ProjectRef, ...string) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) UpSelected(context.Context, compose.ProjectRef, ...string) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) Recreate(context.Context, compose.ProjectRef, ...string) error {
	a.Calls.Add(1)
	return nil
}
func (a *Agent) RemoveStopped(context.Context, compose.ProjectRef, ...string) error {
	a.Calls.Add(1)
	return nil
}

func (a *Agent) ClearFunctionLogs(context.Context, compose.ProjectRef) (contracts.FunctionLogCleanupResult, error) {
	a.Calls.Add(1)
	return contracts.FunctionLogCleanupResult{}, nil
}

type backupEngine struct{}

func (backupEngine) Capture(_ context.Context, dir string, b *contracts.DatabaseBackup, w io.Writer) error {
	if !strings.HasPrefix(b.Slug, "remote-") || !strings.Contains(dir, b.Slug) {
		return dbbackup.ErrSource
	}
	b.ImageID = "sha256:" + strings.Repeat("a", 64)
	b.PostgresVersion, b.SystemID, b.Timeline = 170006, "42", 1
	b.StartLSN, b.EndLSN = "0/100", "0/101"
	_, err := io.WriteString(w, "remote fixture")
	return err
}
func (backupEngine) Verify(_ context.Context, _ contracts.DatabaseBackup, r io.Reader, _ bool) error {
	data, err := io.ReadAll(r)
	if err != nil || string(data) != "remote fixture" {
		return dbbackup.ErrVerification
	}
	return nil
}

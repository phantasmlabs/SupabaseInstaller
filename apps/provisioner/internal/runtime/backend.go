package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/functionlogs"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/proxy"
	"supabase-manager/internal/contracts"
)

type LifecycleRunner interface {
	Pull(ctx context.Context, project compose.ProjectRef) error
	UpDatabase(ctx context.Context, project compose.ProjectRef) error
	StorageObjectCount(ctx context.Context, project compose.ProjectRef) (int64, error)
	VerifyDatabaseBootstrap(ctx context.Context, project compose.ProjectRef) error
	SynchronizeDatabaseRolePasswords(ctx context.Context, project compose.ProjectRef) error
	ReserveDatabaseConfig(ctx context.Context, project compose.ProjectRef, projectID string) (func(context.Context) error, error)
	DeleteDatabaseConfig(ctx context.Context, project compose.ProjectRef, projectID string) error
	UpServices(ctx context.Context, project compose.ProjectRef, services ...string) error
	Stop(ctx context.Context, project compose.ProjectRef) error
	Restart(ctx context.Context, project compose.ProjectRef, services ...string) error
	DownRuntime(ctx context.Context, project compose.ProjectRef) error
	Validate(ctx context.Context, project compose.ProjectRef) error
	UpSelected(ctx context.Context, project compose.ProjectRef, services ...string) error
	Recreate(ctx context.Context, project compose.ProjectRef, services ...string) error
	RecreateRuntime(ctx context.Context, project compose.ProjectRef) error
	RemoveStopped(ctx context.Context, project compose.ProjectRef, services ...string) error
}

type HealthInspector interface {
	Project(ctx context.Context, project health.ProjectRef) (health.Report, error)
}

type templateSource interface {
	Resolve(context.Context, string, bool) (officialtemplate.Snapshot, error)
}

// testTemplateSourceFactory is nil in production. Runtime package tests inject
// a local fixture through it, so tests never make a network call.
var testTemplateSourceFactory func(*projectfs.Root) templateSource

type Backend struct {
	projectFS                   *projectfs.Root
	runner                      LifecycleRunner
	inspector                   HealthInspector
	proxy                       proxy.Client
	acceptanceInspectorFailOnce atomic.Bool
	functions                   *FunctionService
	templates                   templateSource
	provisionerImageRef         string
	useUpstreamResources        bool
	workspaceLocks              sync.Map
}

// SetProvisionerImageRef supplies the exact image running this process for
// project-local collector services. It is deployment configuration, not a
// user-controlled project value.
func (backend *Backend) SetProvisionerImageRef(image string) {
	backend.provisionerImageRef = image
}

// SetUseUpstreamResources selects the deployment-wide defaults before serving requests.
func (backend *Backend) SetUseUpstreamResources(enabled bool) {
	backend.useUpstreamResources = enabled
}

const (
	rollbackBudget       = 4 * time.Minute
	rollbackActionBudget = 90 * time.Second
)

func NewBackend(projectFS *projectfs.Root, runner LifecycleRunner, inspector HealthInspector, proxyClients ...proxy.Client) *Backend {
	proxyClient := proxy.Client(proxy.DisabledClient{})
	if len(proxyClients) > 0 && proxyClients[0] != nil {
		proxyClient = proxyClients[0]
	}
	var templates templateSource
	if testTemplateSourceFactory != nil {
		templates = testTemplateSourceFactory(projectFS)
	} else {
		var err error
		templates, err = officialtemplate.New(filepath.Join(projectFS.BasePath(), ".manager-template-cache"), nil)
		if err != nil {
			panic(err)
		}
	}
	backend := &Backend{projectFS: projectFS, runner: runner, inspector: inspector, proxy: proxyClient, functions: NewFunctionService(projectFS, runner), templates: templates}
	if testTemplateSourceFactory != nil {
		backend.provisionerImageRef = "supabase-provisioner:test"
	}
	return backend
}

// DeployFunction is the only runtime entry point used by the Provisioner HTTP
// boundary. It derives Compose paths from the validated project slug and never
// accepts a caller-controlled Docker command or directory.
func (backend *Backend) DeployFunction(ctx context.Context, request contracts.DeployFunctionRequest) (contracts.FunctionDeploymentResult, error) {
	if request.Slug == "" {
		return contracts.FunctionDeploymentResult{}, fmt.Errorf("server slug is required")
	}
	if request.Archive == nil {
		return contracts.FunctionDeploymentResult{}, fmt.Errorf("function archive is required")
	}
	release, err := backend.beginRuntimeMutation(request.Slug)
	if err != nil {
		return contracts.FunctionDeploymentResult{}, err
	}
	defer release()
	if metadata, metadataErr := backend.projectFS.Metadata(request.Slug); metadataErr == nil && len(metadata.EnabledServices) > 0 {
		enabled := false
		for _, service := range metadata.EnabledServices {
			if service == "functions" {
				enabled = true
				break
			}
		}
		if !enabled {
			return contracts.FunctionDeploymentResult{}, fmt.Errorf("functions service is disabled")
		}
	}
	runtime, err := backend.projectFS.CurrentRuntimeFiles(request.Slug)
	if err != nil {
		return contracts.FunctionDeploymentResult{}, err
	}
	project := compose.ProjectRef{Slug: request.Slug, Dir: runtime.ProjectDir, ComposeFile: runtime.ComposeFile, EnvFile: runtime.EnvFile}
	return backend.functions.Deploy(ctx, project, request, request.Archive)
}

func (backend *Backend) ListFunctions(ctx context.Context, request contracts.FunctionOperationRequest) ([]contracts.FunctionSummary, error) {
	if request.Slug == "" {
		return nil, fmt.Errorf("server slug is required")
	}
	return backend.projectFS.ListFunctions(request.Slug)
}

func (backend *Backend) FunctionLogs(ctx context.Context, slug, name string, query contracts.FunctionLogQuery) (contracts.FunctionLogPage, error) {
	if _, err := backend.projectFS.ProjectPath(slug); err != nil {
		return contracts.FunctionLogPage{}, err
	}
	if err := contracts.ValidateFunctionName(name); err != nil {
		return contracts.FunctionLogPage{}, err
	}
	if err := contracts.ValidateFunctionLogQuery(query); err != nil {
		return contracts.FunctionLogPage{}, err
	}
	logDirectory, logDirectoryErr := backend.projectFS.OpenFunctionLogDirectory(slug)
	if logDirectory != nil {
		defer logDirectory.Close()
	}
	items, err := backend.projectFS.ListFunctions(slug)
	if err != nil {
		return contracts.FunctionLogPage{}, err
	}
	found := false
	for _, item := range items {
		if item.Name == name {
			found = true
			break
		}
	}
	if !found {
		return contracts.FunctionLogPage{}, contracts.ErrFunctionNotFound
	}
	metadata, err := backend.projectFS.Metadata(slug)
	if err != nil {
		return contracts.FunctionLogPage{}, err
	}
	if metadata.ProjectID == "" {
		return contracts.FunctionLogPage{}, errors.New("project metadata identity is missing")
	}
	if errors.Is(logDirectoryErr, os.ErrNotExist) {
		return contracts.FunctionLogPage{Logs: []contracts.FunctionLogRecord{}, Health: contracts.FunctionLogHealth{Status: "not_installed"}, ServerTime: time.Now().UTC()}, nil
	}
	if logDirectoryErr != nil {
		return contracts.FunctionLogPage{}, fmt.Errorf("%w: open database", contracts.ErrFunctionLogsUnavailable)
	}
	snapshot, err := projectfs.OpenFunctionLogFileAt(logDirectory, "function-logs.read.db")
	if errors.Is(err, os.ErrNotExist) {
		return contracts.FunctionLogPage{Logs: []contracts.FunctionLogRecord{}, Health: contracts.FunctionLogHealth{Status: "not_installed"}, ServerTime: time.Now().UTC()}, nil
	}
	if err != nil {
		return contracts.FunctionLogPage{}, fmt.Errorf("%w: open database", contracts.ErrFunctionLogsUnavailable)
	}
	reader, err := functionlogs.OpenReaderFile(snapshot, time.Now)
	if err != nil {
		return contracts.FunctionLogPage{}, fmt.Errorf("%w: open database", contracts.ErrFunctionLogsUnavailable)
	}
	defer reader.Close()
	page, err := reader.Query(ctx, metadata.ProjectID, name, query)
	if err != nil {
		return contracts.FunctionLogPage{}, fmt.Errorf("%w: query database", contracts.ErrFunctionLogsUnavailable)
	}
	healthFile, healthErr := projectfs.OpenFunctionLogFileAt(logDirectory, "health.json")
	if errors.Is(healthErr, os.ErrNotExist) {
		page.Health = contracts.FunctionLogHealth{Status: "offline"}
		return page, nil
	}
	if healthErr != nil {
		return contracts.FunctionLogPage{}, fmt.Errorf("%w: read health", contracts.ErrFunctionLogsUnavailable)
	}
	page.Health, err = functionlogs.ReadHealthSnapshotFile(healthFile, time.Now())
	_ = healthFile.Close()
	if err != nil {
		return contracts.FunctionLogPage{}, fmt.Errorf("%w: read health", contracts.ErrFunctionLogsUnavailable)
	}
	return page, nil
}

func (backend *Backend) ClearFunctionLogs(ctx context.Context, slug string) (contracts.FunctionLogCleanupResult, error) {
	release, err := backend.beginRuntimeMutation(slug)
	if err != nil {
		return contracts.FunctionLogCleanupResult{}, err
	}
	defer release()
	return backend.clearFunctionLogs(ctx, slug)
}

func (backend *Backend) clearFunctionLogs(ctx context.Context, slug string) (contracts.FunctionLogCleanupResult, error) {
	runtime, err := backend.projectFS.CurrentRuntimeFiles(slug)
	if err != nil {
		return contracts.FunctionLogCleanupResult{}, err
	}
	logDirectory, err := backend.projectFS.OpenFunctionLogDirectory(slug)
	if errors.Is(err, os.ErrNotExist) {
		return contracts.FunctionLogCleanupResult{}, nil
	}
	if err != nil {
		return contracts.FunctionLogCleanupResult{}, err
	}
	_ = logDirectory.Close()
	runner, ok := backend.runner.(interface {
		ClearFunctionLogs(context.Context, compose.ProjectRef) (contracts.FunctionLogCleanupResult, error)
	})
	if !ok {
		return contracts.FunctionLogCleanupResult{}, contracts.ErrFunctionLogsUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	project := compose.ProjectRef{Slug: slug, Dir: runtime.ProjectDir, ComposeFile: runtime.ComposeFile, EnvFile: runtime.EnvFile}
	return runner.ClearFunctionLogs(ctx, project)
}

func (backend *Backend) RollbackFunction(ctx context.Context, request contracts.FunctionOperationRequest) (contracts.FunctionDeploymentResult, error) {
	if request.Slug == "" {
		return contracts.FunctionDeploymentResult{}, fmt.Errorf("server slug is required")
	}
	release, err := backend.beginRuntimeMutation(request.Slug)
	if err != nil {
		return contracts.FunctionDeploymentResult{}, err
	}
	defer release()
	runtime, err := backend.projectFS.CurrentRuntimeFiles(request.Slug)
	if err != nil {
		return contracts.FunctionDeploymentResult{}, err
	}
	project := compose.ProjectRef{Slug: request.Slug, Dir: runtime.ProjectDir, ComposeFile: runtime.ComposeFile, EnvFile: runtime.EnvFile}
	return backend.functions.Rollback(ctx, project, request)
}

func (backend *Backend) DeleteFunction(ctx context.Context, request contracts.FunctionOperationRequest) (contracts.FunctionDeploymentResult, error) {
	if request.Slug == "" {
		return contracts.FunctionDeploymentResult{}, fmt.Errorf("server slug is required")
	}
	release, err := backend.beginRuntimeMutation(request.Slug)
	if err != nil {
		return contracts.FunctionDeploymentResult{}, err
	}
	defer release()
	runtime, err := backend.projectFS.CurrentRuntimeFiles(request.Slug)
	if err != nil {
		return contracts.FunctionDeploymentResult{}, err
	}
	project := compose.ProjectRef{Slug: request.Slug, Dir: runtime.ProjectDir, ComposeFile: runtime.ComposeFile, EnvFile: runtime.EnvFile}
	return backend.functions.Delete(ctx, project, request)
}

// EnableAcceptanceInspectorFailure is only wired by the disposable acceptance
// compose environment. It consumes one candidate inspection and lets the
// normal runtime rollback path run against the real Inspector afterward.
func (backend *Backend) EnableAcceptanceInspectorFailure() {
	backend.acceptanceInspectorFailOnce.Store(true)
}

func (backend *Backend) consumeAcceptanceInspectorFailure() bool {
	return backend.acceptanceInspectorFailOnce.CompareAndSwap(true, false)
}

func (backend *Backend) Lifecycle(ctx context.Context, request contracts.LifecycleRequest) error {
	release, err := backend.beginRuntimeMutation(request.Slug)
	if err != nil {
		return err
	}
	defer release()
	runtime, err := backend.projectFS.CurrentRuntimeFiles(request.Slug)
	if err != nil {
		return err
	}
	project := compose.ProjectRef{Slug: request.Slug, Dir: runtime.ProjectDir, ComposeFile: runtime.ComposeFile, EnvFile: runtime.EnvFile}
	switch request.Action {
	case contracts.LifecycleStart:
		if err := backend.runner.UpDatabase(ctx, project); err != nil {
			return err
		}
		if err := backend.runner.VerifyDatabaseBootstrap(ctx, project); err != nil {
			return err
		}
		if err := backend.runner.SynchronizeDatabaseRolePasswords(ctx, project); err != nil {
			return err
		}
		return backend.runner.UpServices(ctx, project, "auth", "auth-templates", "rest", "meta", "studio", "api-gw")
	case contracts.LifecycleStop:
		return backend.runner.Stop(ctx, project)
	case contracts.LifecycleRestart:
		if err := backend.runner.Restart(ctx, project); err != nil {
			return err
		}
		// Compose restart only affects containers that already exist. Ensure the
		// auth template helper is recreated when an older runtime or manual
		// cleanup removed it.
		return backend.runner.UpServices(ctx, project, "auth-templates")
	case contracts.LifecycleDeleteRuntime:
		return backend.runner.DownRuntime(ctx, project)
	case contracts.LifecycleDeleteData:
		if err := backend.projectFS.CheckReconcileProjectPath(request.Slug); err != nil {
			return err
		}
		metadata, err := backend.projectFS.Metadata(request.Slug)
		metadataMissing := errors.Is(err, projectfs.ErrNotFound)
		if err != nil && !metadataMissing {
			return err
		}
		// The Manager owns the authoritative project record and sends its
		// authenticated name with destructive requests. A failed installation
		// can leave Provisioner metadata without ProjectName, so rejecting against
		// that empty/stale value would make the project impossible to delete.
		expectedName := metadata.ProjectName
		if request.ProjectName != "" {
			expectedName = request.ProjectName
		}
		if metadataMissing && request.ProjectName == "" {
			return fmt.Errorf("server metadata is missing and Manager server name was not provided")
		}
		if request.ConfirmProjectName == "" || request.ConfirmProjectName != expectedName {
			return fmt.Errorf("exact server name confirmation is required")
		}
		if metadata.ProjectID != "" && request.ProjectID != metadata.ProjectID {
			return fmt.Errorf("server identity does not match deletion request")
		}
		if err := backend.runner.DownRuntime(ctx, project); err != nil {
			return err
		}
		if err := backend.proxy.Remove(ctx, request.Slug); err != nil {
			return fmt.Errorf("remove managed nginx site: %w", err)
		}
		// Down preserves volumes. Release the matching installed volume only
		// for confirmed data deletion, so the slug can be safely reused.
		if metadata.Revision > 0 && metadata.ProjectID != "" && metadata.Slug == request.Slug {
			if err := backend.runner.DeleteDatabaseConfig(ctx, project, metadata.ProjectID); err != nil {
				return err
			}
		}
		return backend.projectFS.DeleteProjectData(request.Slug)
	default:
		return fmt.Errorf("unsupported lifecycle action %q", request.Action)
	}
}

func (backend *Backend) Inspect(ctx context.Context, request contracts.InspectProjectRequest) (contracts.InspectProjectResponse, error) {
	enabled := request.EnabledServices
	if len(enabled) == 0 {
		enabled = []string{"db", "auth", "rest", "meta", "studio", "api-gw"}
	}
	report, err := backend.inspector.Project(ctx, health.ProjectRef{Slug: request.Slug, Enabled: enabled})
	if err != nil {
		return contracts.InspectProjectResponse{}, err
	}
	return contracts.InspectProjectResponse{ProjectID: request.ProjectID, Health: report.Health, Services: report.Services, CheckedAt: report.CheckedAt}, nil
}

// HostResources exposes only capacity/usage metrics needed by the Manager
// landing page. No project secrets or rendered files are returned.
func (backend *Backend) HostResources(ctx context.Context) (contracts.HostResources, error) {
	inspector, ok := backend.inspector.(interface {
		HostResources(context.Context, string) (contracts.HostResources, error)
	})
	if !ok {
		return contracts.HostResources{}, fmt.Errorf("host resource inspection is unavailable")
	}
	return inspector.HostResources(ctx, backend.projectFS.BasePath())
}

// HostPortAvailable checks Docker's host-side published ports through the
// provisioner network namespace.
func (backend *Backend) HostPortAvailable(ctx context.Context, port int) (bool, error) {
	inspector, ok := backend.inspector.(interface {
		HostPortAvailable(context.Context, int) (bool, error)
	})
	if !ok {
		return false, fmt.Errorf("host port inspection is unavailable")
	}
	return inspector.HostPortAvailable(ctx, port)
}

func (backend *Backend) LoginReport(ctx context.Context, slug string) (contracts.LoginReport, error) {
	files, err := backend.projectFS.CurrentRuntimeFiles(slug)
	if err != nil {
		return contracts.LoginReport{}, err
	}
	runner, ok := backend.runner.(interface {
		LoginReport(context.Context, compose.ProjectRef) (contracts.LoginReport, error)
	})
	if !ok {
		return contracts.LoginReport{}, errors.New("login reporting unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return runner.LoginReport(ctx, compose.ProjectRef{Slug: slug, Dir: files.ProjectDir, ComposeFile: files.ComposeFile, EnvFile: files.EnvFile})
}

package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	managerfunctions "supabase-manager/apps/manager/internal/functions"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type logsProvisionerFake struct {
	page  contracts.FunctionLogPage
	err   error
	slug  string
	name  string
	query contracts.FunctionLogQuery
}

func (*logsProvisionerFake) DeployFunction(context.Context, string, string, string, io.Reader) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, nil
}
func (*logsProvisionerFake) ListFunctions(context.Context, string) ([]contracts.FunctionSummary, error) {
	return nil, nil
}
func (f *logsProvisionerFake) FunctionLogs(_ context.Context, slug, name string, query contracts.FunctionLogQuery) (contracts.FunctionLogPage, error) {
	f.slug, f.name, f.query = slug, name, query
	return f.page, f.err
}
func (f *logsProvisionerFake) ClearFunctionLogs(_ context.Context, slug string) (contracts.FunctionLogCleanupResult, error) {
	f.slug = slug
	return contracts.FunctionLogCleanupResult{DeletedLogs: 3, DeletedSnapshotFiles: 1}, f.err
}
func (f *logsProvisionerFake) CleanWorkspace(_ context.Context, slug string, _ contracts.WorkspaceCleanupOptions) (contracts.WorkspaceCleanupResult, error) {
	f.slug = slug
	return contracts.WorkspaceCleanupResult{TemporaryDirectories: 3}, f.err
}
func (*logsProvisionerFake) RollbackFunction(context.Context, string, string, string) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, nil
}
func (*logsProvisionerFake) DeleteFunction(context.Context, string, string, string) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, nil
}

func logsHandler(t *testing.T, fake *logsProvisionerFake) http.Handler {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	p := contracts.Project{ID: "p-1", Name: "Bee", Slug: "bee", Services: contracts.Services{Functions: true}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), p, contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: "bee.example.com"}, Services: p.Services}); err != nil {
		t.Fatal(err)
	}
	other := contracts.Project{ID: "p-2", Name: "Wasp", Slug: "wasp", Services: contracts.Services{Functions: true}, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateProject(context.Background(), other, contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: "wasp.example.com"}, Services: other.Services}); err != nil {
		t.Fatal(err)
	}
	projects := project.NewService(database, func() string { return "unused" }, time.Now)
	service := managerfunctions.NewService(database, nil, nil, fake, time.Now)
	mux := http.NewServeMux()
	RegisterFunctionsRoutes(mux, FunctionsOptions{Service: service, Projects: projects})
	return mux
}

func TestFunctionLogsPublicRouteMappings(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		fake       *logsProvisionerFake
		want       int
		code       string
	}{
		{"success", "/api/projects/p-1/functions/demo/logs", &logsProvisionerFake{page: contracts.FunctionLogPage{Logs: []contracts.FunctionLogRecord{}, Health: contracts.FunctionLogHealth{Status: "healthy"}}}, 200, `"hasMoreNewer":false`},
		{"invalid query", "/api/projects/p-1/functions/demo/logs?limit=nope", &logsProvisionerFake{}, 400, "INVALID_FUNCTION_LOG_QUERY"},
		{"invalid name", "/api/projects/p-1/functions/Bad/logs", &logsProvisionerFake{}, 400, "INVALID_FUNCTION_NAME"},
		{"missing project", "/api/projects/missing/functions/demo/logs", &logsProvisionerFake{}, 404, "PROJECT_NOT_FOUND"},
		{"unknown function", "/api/projects/p-1/functions/demo/logs", &logsProvisionerFake{err: &provisioner.ClientError{Code: "FUNCTION_NOT_FOUND", Status: 404}}, 404, "FUNCTION_NOT_FOUND"},
		{"unavailable", "/api/projects/p-1/functions/demo/logs", &logsProvisionerFake{err: errors.New("/private/secret SQL")}, 502, "FUNCTION_LOGS_UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			logsHandler(t, tc.fake).ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if response.Code != tc.want || !strings.Contains(response.Body.String(), tc.code) || strings.Contains(response.Body.String(), "private") || strings.Contains(response.Body.String(), "SQL") {
				t.Fatalf("response=%d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestFunctionLogsRouteRequiresSessionThroughRouter(t *testing.T) {
	database, _ := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	defer database.Close()
	authService := auth.NewService(database, auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}), strings.NewReader(strings.Repeat("x", 4096)), time.Now)
	handler := NewRouter(RouterOptions{Auth: AuthOptions{Service: authService}, Functions: managerfunctions.NewService(nil, nil, nil, &logsProvisionerFake{}, time.Now), Projects: ProjectOptions{Projects: project.NewService(database, func() string { return "p" }, time.Now)}})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/p/functions/demo/logs", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestFunctionLogsPublicRouteForwardsResolvedIdentityAndDefaultQuery(t *testing.T) {
	fake := &logsProvisionerFake{page: contracts.FunctionLogPage{Logs: []contracts.FunctionLogRecord{}}}
	response := httptest.NewRecorder()
	logsHandler(t, fake).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/p-1/functions/demo/logs", nil))
	if response.Code != http.StatusOK || fake.slug != "bee" || fake.name != "demo" || fake.query != (contracts.FunctionLogQuery{Limit: 200}) {
		t.Fatalf("response/forwarding = %d slug=%q name=%q query=%#v", response.Code, fake.slug, fake.name, fake.query)
	}
}

func TestFunctionLogsPublicRouteForwardsExactExplicitQuery(t *testing.T) {
	cursor, err := contracts.EncodeFunctionLogCursor(contracts.FunctionLogCursor{Timestamp: time.Date(2026, 9, 4, 1, 2, 3, 4, time.UTC), ID: "event/id?&"})
	if err != nil {
		t.Fatal(err)
	}
	want := contracts.FunctionLogQuery{Limit: 17, Before: cursor, Level: "warn", Search: "雪 & tea/?"}
	values := url.Values{"limit": {"17"}, "before": {cursor}, "level": {"warn"}, "search": {want.Search}}
	fake := &logsProvisionerFake{page: contracts.FunctionLogPage{Logs: []contracts.FunctionLogRecord{}}}
	response := httptest.NewRecorder()
	path := "/api/projects/p-1/functions/demo/logs?" + values.Encode()
	logsHandler(t, fake).ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	if response.Code != http.StatusOK || fake.slug != "bee" || fake.name != "demo" || fake.query != want {
		t.Fatalf("response/forwarding = %d slug=%q name=%q query=%#v want=%#v", response.Code, fake.slug, fake.name, fake.query, want)
	}
}

func TestFunctionLogsPublicRouteUsesSelectedProjectsSlug(t *testing.T) {
	fake := &logsProvisionerFake{page: contracts.FunctionLogPage{Logs: []contracts.FunctionLogRecord{}}}
	response := httptest.NewRecorder()
	logsHandler(t, fake).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/p-2/functions/demo/logs", nil))
	if response.Code != http.StatusOK || fake.slug != "wasp" {
		t.Fatalf("status/slug = %d/%q", response.Code, fake.slug)
	}
}

func TestClearFunctionLogsUsesSelectedProject(t *testing.T) {
	fake := &logsProvisionerFake{}
	response := httptest.NewRecorder()
	logsHandler(t, fake).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/projects/p-2/functions/logs/clear", nil))
	if response.Code != http.StatusOK || fake.slug != "wasp" || !strings.Contains(response.Body.String(), `"deletedLogs":3`) {
		t.Fatalf("response = %d %s, slug = %q", response.Code, response.Body.String(), fake.slug)
	}
}

func TestWorkspaceCleanupConflictMessages(t *testing.T) {
	for code, want := range map[string]string{"WORKSPACE_BUSY": "WORKSPACE_BUSY", "WORKSPACE_ROTATION": "WORKSPACE_ROTATION", "TARGET_MISMATCH": "TARGET_MISMATCH", "WORKSPACE_ROTATION_PENDING": "WORKSPACE_ROTATION_PENDING", "PROVISIONER_ERROR": "WORKSPACE_CONFLICT"} {
		handler := logsHandler(t, &logsProvisionerFake{err: &provisioner.ClientError{Status: 409, Code: code, Message: "unsafe-private-detail"}})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("POST", "/api/projects/p-1/workspace/cleanup", strings.NewReader("{}")))
		if w.Code != 409 || !strings.Contains(w.Body.String(), want) || strings.Contains(w.Body.String(), "unsafe-private-detail") {
			t.Fatalf("%s: %d %s", code, w.Code, w.Body.String())
		}
	}
}

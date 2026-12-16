package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/configuration"
	managerfunctions "supabase-manager/apps/manager/internal/functions"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/project"
	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type rejectingFunctionsProvisioner struct{ calls int }

func (f *rejectingFunctionsProvisioner) called() error {
	f.calls++
	return errors.New("standalone provisioner was called")
}
func (f *rejectingFunctionsProvisioner) DeployFunction(context.Context, string, string, string, io.Reader) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, f.called()
}
func (f *rejectingFunctionsProvisioner) ListFunctions(context.Context, string) ([]contracts.FunctionSummary, error) {
	return nil, f.called()
}
func (f *rejectingFunctionsProvisioner) FunctionLogs(context.Context, string, string, contracts.FunctionLogQuery) (contracts.FunctionLogPage, error) {
	return contracts.FunctionLogPage{}, f.called()
}
func (f *rejectingFunctionsProvisioner) RollbackFunction(context.Context, string, string, string) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, f.called()
}
func (f *rejectingFunctionsProvisioner) DeleteFunction(context.Context, string, string, string) (contracts.FunctionDeploymentResult, error) {
	return contracts.FunctionDeploymentResult{}, f.called()
}

func (f *rejectingFunctionsProvisioner) ClearFunctionLogs(context.Context, string) (contracts.FunctionLogCleanupResult, error) {
	return contracts.FunctionLogCleanupResult{}, f.called()
}
func (f *rejectingFunctionsProvisioner) CleanWorkspace(context.Context, string, contracts.WorkspaceCleanupOptions) (contracts.WorkspaceCleanupResult, error) {
	return contracts.WorkspaceCleanupResult{}, f.called()
}

func haRoutesFixture(t *testing.T) (*http.ServeMux, *store.Store, string, *rejectingFunctionsProvisioner) {
	t.Helper()
	db := deploymentDatabase(t)
	draft := projectDraftFixture()
	draft.Configuration.Services.Functions = true
	projects := project.NewService(db, func() string { return "ha-project" }, time.Now)
	if _, err := projects.Create(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE project_deployments SET mode='ha', node_id='node-a', generation=2 WHERE project_id='ha-project'`); err != nil {
		t.Fatal(err)
	}
	spoolDirectory := filepath.Join(t.TempDir(), "spool")
	spool, err := managerfunctions.NewSpool(spoolDirectory)
	if err != nil {
		t.Fatal(err)
	}
	fake := &rejectingFunctionsProvisioner{}
	service := managerfunctions.NewService(db, operation.NewService(db, func() string { return "function-op" }, time.Now), spool, fake, time.Now)
	mux := http.NewServeMux()
	RegisterFunctionsRoutes(mux, FunctionsOptions{Service: service, Projects: projects})
	return mux, db, spoolDirectory, fake
}

func functionDeployRequest(t *testing.T) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("archive", "demo.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("zip fixture")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/projects/ha-project/functions/demo/deploy", &body)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestHAFunctionsRoutesRejectBeforeSpoolOrProvisioner(t *testing.T) {
	for _, action := range []struct {
		name    string
		request func(*testing.T) *http.Request
	}{
		{"list", func(*testing.T) *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/projects/ha-project/functions", nil)
		}},
		{"logs", func(*testing.T) *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/projects/ha-project/functions/demo/logs", nil)
		}},
		{"clear", func(*testing.T) *http.Request {
			return httptest.NewRequest(http.MethodPost, "/api/projects/ha-project/functions/logs/clear", nil)
		}},
		{"cleanup", func(*testing.T) *http.Request {
			return httptest.NewRequest(http.MethodPost, "/api/projects/ha-project/workspace/cleanup", strings.NewReader("{}"))
		}},
		{"deploy", functionDeployRequest},
		{"rollback", func(*testing.T) *http.Request {
			return httptest.NewRequest(http.MethodPost, "/api/projects/ha-project/functions/demo/rollback", nil)
		}},
		{"delete", func(*testing.T) *http.Request {
			return httptest.NewRequest(http.MethodDelete, "/api/projects/ha-project/functions/demo", strings.NewReader(`{"confirmation":"demo"}`))
		}},
	} {
		t.Run(action.name, func(t *testing.T) {
			mux, _, spoolDirectory, fake := haRoutesFixture(t)
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, action.request(t))
			if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "DEPLOYMENT_UNAVAILABLE") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			entries, err := os.ReadDir(spoolDirectory)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 || fake.calls != 0 {
				t.Fatalf("HA action reached standalone resources: spool=%d provisioner=%d", len(entries), fake.calls)
			}
		})
	}
}

func TestFunctionsRouteRejectsCorruptPersistedMode(t *testing.T) {
	mux, db, spoolDirectory, fake := haRoutesFixture(t)
	if _, err := db.DB().Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE project_deployments SET mode='unknown' WHERE project_id='ha-project'`); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/ha-project/functions", nil))
	if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "DEPLOYMENT_UNAVAILABLE") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	entries, err := os.ReadDir(spoolDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 || fake.calls != 0 {
		t.Fatalf("corrupt deployment reached standalone resources: spool=%d provisioner=%d", len(entries), fake.calls)
	}
}

type outboundCounter struct{ calls int }

func (counter *outboundCounter) RoundTrip(*http.Request) (*http.Response, error) {
	counter.calls++
	return nil, errors.New("unexpected outbound request")
}

func TestHAAuthAdminRouteMapsDeploymentUnavailableBeforeOutbound(t *testing.T) {
	db := deploymentDatabase(t)
	projects := project.NewService(db, func() string { return "ha-auth" }, time.Now)
	draft := projectDraftFixture()
	draft.Configuration.Services.Auth = true
	draft.Configuration.Network.APIPort = 8001
	if _, err := projects.Create(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE project_deployments SET mode='ha' WHERE project_id='ha-auth'`); err != nil {
		t.Fatal(err)
	}
	cipher, err := managersecrets.NewCipher(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	counter := &outboundCounter{}
	admin := authadmin.New(db, cipher, &http.Client{Transport: counter}, func(contracts.NetworkConfig) string { return "http://127.0.0.1:1/auth/v1" })
	mux := http.NewServeMux()
	RegisterProjectRoutes(mux, ProjectOptions{Projects: projects, AuthAdmin: admin})
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/ha-auth/auth/users", nil))
	if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "DEPLOYMENT_UNAVAILABLE") || counter.calls != 0 {
		t.Fatalf("status=%d body=%s outbound=%d", response.Code, response.Body.String(), counter.calls)
	}
}

func TestHAConfigurationReadAvailableAndMutationUnavailable(t *testing.T) {
	db := deploymentDatabase(t)
	projects := project.NewService(db, func() string { return "ha-config" }, time.Now)
	draft := projectDraftFixture()
	if _, err := projects.Create(context.Background(), draft); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE project_deployments SET mode='ha', node_id='node-config', generation=3 WHERE project_id='ha-config'`); err != nil {
		t.Fatal(err)
	}
	orchestrator := configuration.NewOrchestrator(db, operation.NewService(db, func() string { return "config-op" }, time.Now))
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: orchestrator, Projects: projects})

	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/projects/ha-config/configuration", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"revision":1`) {
		t.Fatalf("GET status=%d body=%s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	body := `{"value":{"domain":"changed.example.com","siteUrl":"https://changed.example.com","supabaseVersion":"self-hosted/v0.8.0"}}`
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/ha-config/configuration/general", strings.NewReader(body)))
	if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "DEPLOYMENT_UNAVAILABLE") {
		t.Fatalf("PATCH status=%d body=%s", response.Code, response.Body.String())
	}
	assertDeploymentAndRevision(t, db, "ha-config", 1)
}

func TestConfigurationPatchRejectsTopologyFieldsAndPreservesDeployment(t *testing.T) {
	for _, field := range []string{"deploymentMode", "deployment", "mode", "nodeId", "generation"} {
		t.Run(field, func(t *testing.T) {
			db := deploymentDatabase(t)
			projects := project.NewService(db, func() string { return "topology-project" }, time.Now)
			if _, err := projects.Create(context.Background(), projectDraftFixture()); err != nil {
				t.Fatal(err)
			}
			if _, err := db.DB().Exec(`UPDATE project_deployments SET mode='ha', node_id='node-original', generation=6 WHERE project_id='topology-project'`); err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(db, operation.NewService(db, func() string { return "unused-op" }, time.Now)), Projects: projects})
			body := `{"value":{"domain":"bee.example.com","siteUrl":"https://example.com","supabaseVersion":"self-hosted/v0.8.0","` + field + `":"forbidden"}}`
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/projects/topology-project/configuration/general", strings.NewReader(body)))
			if response.Code != http.StatusUnprocessableEntity || !strings.Contains(response.Body.String(), "INVALID_CONFIGURATION") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			assertDeploymentAndRevision(t, db, "topology-project", 1)
		})
	}
}

func assertDeploymentAndRevision(t *testing.T, db *store.Store, projectID string, revision int64) {
	t.Helper()
	deployment, err := db.GetProjectDeployment(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	if deployment.Mode != contracts.DeploymentModeHA || deployment.NodeID == "" || deployment.Generation <= 1 {
		t.Fatalf("deployment changed: %#v", deployment)
	}
	snapshot, err := db.GetDesiredConfiguration(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Revision != revision {
		t.Fatalf("configuration revision=%d, want %d", snapshot.Revision, revision)
	}
}

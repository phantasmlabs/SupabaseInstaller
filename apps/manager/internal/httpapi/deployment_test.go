package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/configuration"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func deploymentDatabase(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func deploymentTLSRequest(t *testing.T, method, target string, draft []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if len(draft) > 0 {
		if err := w.WriteField("draft", string(draft)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.WriteField("certificateName", "origin"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"certificate", "privateKey"} {
		part, err := w.CreateFormFile(name, name+".pem")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("fixture-" + name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, target, &body)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestCreateDeploymentModeJSONAndMultipart(t *testing.T) {
	for _, format := range []string{"json", "multipart"} {
		for _, tc := range []struct {
			mode contracts.DeploymentMode
			code string
		}{
			{"", ""}, {contracts.DeploymentModeStandalone, ""}, {contracts.DeploymentModeHA, "DEPLOYMENT_UNAVAILABLE"}, {"unknown", "INVALID_DEPLOYMENT_MODE"},
		} {
			t.Run(format+"/"+string(tc.mode), func(t *testing.T) {
				db := deploymentDatabase(t)
				installer, stager := &fakeInstaller{}, &fakeManagedTLSStager{}
				mux := http.NewServeMux()
				RegisterProjectRoutes(mux, ProjectOptions{Projects: project.NewService(db, func() string { return "p" }, time.Now), Installer: installer, ManagedTLS: stager})
				draft := projectDraftFixture()
				draft.Deployment.Mode = tc.mode
				payload, err := json.Marshal(draft)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "/api/projects", bytes.NewReader(payload))
				if format == "multipart" {
					r = deploymentTLSRequest(t, http.MethodPost, "/api/projects", payload)
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if tc.code == "" {
					if w.Code != http.StatusAccepted {
						t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
					}
					p, err := db.GetProject(context.Background(), "p")
					if err != nil || p.Deployment != contracts.LocalDeployment() {
						t.Fatalf("deployment=%#v err=%v", p.Deployment, err)
					}
					return
				}
				if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), tc.code) {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
				rows, err := db.ListProjects(context.Background())
				if err != nil || len(rows) != 0 || installer.projectID != "" || len(stager.input.PrivateKeyPEM) != 0 {
					t.Fatalf("unsupported deployment caused side effects: rows=%d installer=%q tls=%d err=%v", len(rows), installer.projectID, len(stager.input.PrivateKeyPEM), err)
				}
			})
		}
	}
}

func TestMalformedDeploymentRejectedBeforeStaging(t *testing.T) {
	db := deploymentDatabase(t)
	installer, stager := &fakeInstaller{}, &fakeManagedTLSStager{}
	mux := http.NewServeMux()
	projects := project.NewService(db, func() string { t.Fatal("allocated project ID"); return "" }, time.Now)
	RegisterProjectRoutes(mux, ProjectOptions{Projects: projects, Installer: installer, ManagedTLS: stager})
	draft, err := json.Marshal(projectDraftFixture())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		`"deployment":null`, `"deployment":{}`, `"deployment":{"mode":""}`,
		`"deployment":{"mode":"standalone","nodeId":"local"}`,
		`"deployment":{"mode":"ha","mode":"standalone"}`,
		`"deployment":{"mode":"ha"},"deployment":{"mode":"standalone"}`,
		`"deploymentMode":"ha"`,
	} {
		payload := []byte("{" + field + "," + string(draft[1:]))
		for _, req := range []*http.Request{
			httptest.NewRequest(http.MethodPost, "/api/projects", bytes.NewReader(payload)),
			deploymentTLSRequest(t, http.MethodPost, "/api/projects", payload),
		} {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_REQUEST") {
				t.Fatalf("field %s: status=%d body=%s", field, w.Code, w.Body.String())
			}
		}
	}
	if installer.projectID != "" || len(stager.input.PrivateKeyPEM) != 0 {
		t.Fatal("malformed deployment reached the installer or TLS stager")
	}
}

func TestUnavailableDeploymentCannotReachStandalonePublicActions(t *testing.T) {
	for _, placement := range []struct{ name, mutation string }{
		{"ha", "UPDATE project_deployments SET mode='ha'"},
		{"remote", "UPDATE project_deployments SET node_id='remote'"},
		{"stale", "UPDATE project_deployments SET generation=2"},
		{"missing", "DELETE FROM project_deployments"},
	} {
		for _, action := range []string{"start", "stop", "restart", "retry", "rollback", "delete"} {
			t.Run(placement.name+"/"+action, func(t *testing.T) {
				db := deploymentDatabase(t)
				projects := project.NewService(db, func() string { return "p" }, time.Now)
				if _, err := projects.Create(context.Background(), projectDraftFixture()); err != nil {
					t.Fatal(err)
				}
				if _, err := db.DB().Exec(placement.mutation); err != nil {
					t.Fatal(err)
				}
				installer, lifecycle := &fakeInstaller{}, &fakeLifecycle{}
				mux := http.NewServeMux()
				RegisterProjectRoutes(mux, ProjectOptions{Projects: projects, Installer: installer, Lifecycle: lifecycle})
				r := httptest.NewRequest(http.MethodPost, "/api/projects/p/"+action, nil)
				if action == "delete" {
					r = httptest.NewRequest(http.MethodDelete, "/api/projects/p", strings.NewReader(`{"mode":"data","confirmation":"bee"}`))
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "DEPLOYMENT_UNAVAILABLE") {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
				if installer.projectID != "" || lifecycle.action != "" || lifecycle.forceDelete {
					t.Fatal("dispatched to standalone executor")
				}
			})
		}
	}
}

func TestHAConfigurationTLSRejectsBeforeStaging(t *testing.T) {
	db := deploymentDatabase(t)
	projects := project.NewService(db, func() string { return "p" }, time.Now)
	if _, err := projects.Create(context.Background(), projectDraftFixture()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec("UPDATE project_deployments SET mode='ha' WHERE project_id='p'"); err != nil {
		t.Fatal(err)
	}
	stager := &fakeManagedTLSStager{}
	mux := http.NewServeMux()
	RegisterConfigurationRoutes(mux, ConfigurationOptions{Orchestrator: configuration.NewOrchestrator(db, operation.NewService(db, func() string { return "op" }, time.Now)), ManagedTLS: stager})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, deploymentTLSRequest(t, http.MethodPatch, "/api/projects/p/configuration/network/tls", nil))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "DEPLOYMENT_UNAVAILABLE") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(stager.input.PrivateKeyPEM) != 0 {
		t.Fatal("TLS was staged for HA")
	}
	snapshot, err := db.GetDesiredConfiguration(context.Background(), "p")
	if err != nil || snapshot.Revision != 1 || snapshot.Configuration.Network.ManagedTLS != nil {
		t.Fatalf("configuration changed: %#v err=%v", snapshot, err)
	}
}

type rejectDeploymentInspector struct{ t *testing.T }

func (f rejectDeploymentInspector) Inspect(context.Context, contracts.InspectProjectRequest) (contracts.InspectProjectResponse, error) {
	f.t.Error("HA queried local runtime health")
	return contracts.InspectProjectResponse{}, nil
}

func TestHAProjectMetadataRemainsReadableWithoutLocalInspection(t *testing.T) {
	db := deploymentDatabase(t)
	projects := project.NewService(db, func() string { return "p" }, time.Now)
	if _, err := projects.Create(context.Background(), projectDraftFixture()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec("UPDATE project_deployments SET mode='ha' WHERE project_id='p'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec("UPDATE projects SET status='RUNNING', health='HEALTHY' WHERE id='p'"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterProjectRoutes(mux, ProjectOptions{Projects: projects, Inspector: rejectDeploymentInspector{t}})
	for _, target := range []string{"/api/projects/p", "/api/projects"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"mode":"ha"`) || !strings.Contains(w.Body.String(), `"health":"UNKNOWN"`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	}
}

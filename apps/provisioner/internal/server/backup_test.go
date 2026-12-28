package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/projectfs"
	provisionerruntime "supabase-manager/apps/provisioner/internal/runtime"
	"supabase-manager/internal/contracts"
)

type backupEngine struct {
	calls       int
	projectPath string
}

func (e *backupEngine) Capture(_ context.Context, path string, b *contracts.DatabaseBackup, dst io.Writer) error {
	e.calls++
	if path != e.projectPath {
		return dbbackup.ErrSource
	}
	if b.BackupID == "broken" {
		return errors.New("private fixture detail")
	}
	b.ImageID = "sha256:" + strings.Repeat("7", 64)
	b.PostgresVersion = 170006
	b.SystemID = "42"
	b.Timeline = 1
	b.StartLSN, b.EndLSN = "0/100", "0/101"
	_, err := io.WriteString(dst, "sensitive test bytes")
	return err
}
func (*backupEngine) Verify(_ context.Context, _ contracts.DatabaseBackup, src io.Reader, _ bool) error {
	_, err := io.Copy(io.Discard, src)
	return err
}

func TestPrivateBackupsRequireIdentityAndRecoverWithoutSource(t *testing.T) {
	const path = "/internal/v1/backups"
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backend := provisionerruntime.NewBackend(root, compose.NewRunner(&serverCaptureExecutor{}), health.NewInspector(&serverSequenceSource{}))
	opts := Options{ManagerToken: strings.Repeat("a", 32), ProjectFS: root, Backend: backend}
	req := contracts.DatabaseBackupRequest{BackupID: "op-1", ProjectID: "project-1", Slug: "bee", Revision: 1}
	if w := authenticatedJSON(t, New(opts), path, req); w.Code != 503 {
		t.Fatal("disabled repository accepted backup")
	}
	dir := t.TempDir()
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "key")
	if err = os.WriteFile(key, []byte(strings.Repeat("ab", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	engine := &backupEngine{projectPath: filepath.Join(root.BasePath(), "bee")}
	opts.Backups, err = dbbackup.Open(dir, key, engine)
	if err != nil {
		t.Fatal(err)
	}
	h := New(opts)
	coordination := func(h http.Handler) bool {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+opts.ManagerToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var data map[string]bool
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil {
			t.Fatalf("invalid coordination capabilities: %d", w.Code)
		}
		return data["storageCoordination"]
	}
	if coordination(h) {
		t.Fatal("advertised a lock capability without a coordinator")
	}
	dockerOptions := opts
	dockerOptions.Backups, err = dbbackup.Open(dir, key, dbbackup.Docker{})
	if err != nil || !coordination(New(dockerOptions)) {
		t.Fatal("missing storage coordination capability")
	}
	invalid := req
	invalid.CoordinateStorage = true
	if w := authenticatedJSON(t, h, path, invalid); w.Code != 400 {
		t.Fatal("accepted a metadata lock for a database-only backup")
	}
	wal := func(project, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path+"/wal/"+project, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if wal(req.ProjectID, "").Code != 401 || wal("bad!", opts.ManagerToken).Code != 400 {
		t.Fatal("WAL status missing authentication or project validation")
	}
	if w := wal(req.ProjectID, opts.ManagerToken); w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(w.Body.String()) != `{"wal":null}` {
		t.Fatal("unexpected inactive WAL response")
	}
	for _, m := range []string{"GET", "POST"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(m, path, nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s returned %d", m, w.Code)
		}
	}
	if w := authenticatedJSON(t, h, path, map[string]any{"slug": "bee", "imageId": "other"}); w.Code != 400 {
		t.Fatal("accepted custom image")
	}
	if w := authenticatedJSON(t, h, path+"/check", req); w.Code != 503 {
		t.Fatalf("missing check returned %d", w.Code)
	}
	if _, err = root.UpdateMetadata("bee", func(m *projectfs.Metadata) error {
		m.ProjectID, m.Revision = req.ProjectID, req.Revision
		m.TemplateSHA256 = strings.Repeat("1", 64)
		m.Configuration.Services.Database = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	other := req
	invalid.Scope = contracts.BackupScopeLocal
	if w := authenticatedJSON(t, h, path, invalid); w.Code != 422 || !strings.Contains(w.Body.String(), "BACKUP_COORDINATION") || engine.calls != 0 {
		t.Fatal("coordinated a disabled Storage service")
	}
	other.ProjectID = "wrong"
	stale := req
	stale.Revision++
	for _, bad := range []contracts.DatabaseBackupRequest{other, stale} {
		if w := authenticatedJSON(t, h, path, bad); w.Code != 409 || engine.calls != 0 {
			t.Fatal("contacted mismatched source")
		}
	}
	broken := req
	broken.BackupID = "broken"
	if w := authenticatedJSON(t, h, path, broken); w.Code != 503 || strings.Contains(w.Body.String(), "private fixture") {
		t.Fatal("leaked internal diagnostics")
	}
	w := authenticatedJSON(t, h, path, req)
	var b contracts.DatabaseBackup
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.Validate(req) != nil || strings.Contains(w.Body.String(), "sensitive") {
		t.Fatalf("invalid public evidence, code %d", w.Code)
	}
	if err = root.DeleteProjectData("bee"); err != nil {
		t.Fatal(err)
	}
	check := authenticatedJSON(t, h, path+"/check", req)
	if check.Code != 200 || check.Body.String() != w.Body.String() || engine.calls != 2 {
		t.Fatal("recovery recaptured or required source")
	}
	if err := os.WriteFile(filepath.Join(dir, ".wal-"+req.ProjectID), []byte("private fixture detail"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := wal(req.ProjectID, opts.ManagerToken); w.Code != 503 || strings.Contains(w.Body.String(), dir) || strings.Contains(w.Body.String(), "private") {
		t.Fatal("failed to isolate unreadable WAL status")
	}
}

func TestMigrationRequiresStableLiveProject(t *testing.T) {
	root, err := projectfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backend := provisionerruntime.NewBackend(root, compose.NewRunner(&serverCaptureExecutor{}), nil)
	handler := New(Options{ManagerToken: strings.Repeat("a", 32), ProjectFS: root, Backend: backend})
	req := contracts.BackupIdentityMigration{ProjectID: "project-1", Slug: "bee", Revision: 1, Proof: strings.Repeat("f", 64)}
	attempt := func(want int) {
		t.Helper()
		response := authenticatedJSON(t, handler, "/internal/v1/backups/migrate-identity", req)
		if response.Code != want || req.Proof != "" && strings.Contains(response.Body.String(), req.Proof) {
			t.Fatalf("unsafe migration result, status %d, expected %d", response.Code, want)
		}
	}
	_, err = root.UpdateMetadata(req.Slug, func(m *projectfs.Metadata) error {
		m.ProjectID = req.ProjectID
		m.Revision = 1
		m.Configuration.Revision = 1
		m.Configuration.Services.Database = true
		m.Rotation = &projectfs.RotationJournal{Phase: "pending"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt(409) // An unresolved journal without an active owner is a conflict.
	_, err = root.UpdateMetadata(req.Slug, func(m *projectfs.Metadata) error { m.Rotation = nil; return nil })
	if err != nil {
		t.Fatal(err)
	}
	req.Revision = 2
	attempt(409)
	req.Revision = 1
	req.ProjectID = "another"
	attempt(409)
	req.ProjectID = "project-1"
	req.Proof = ""
	attempt(400)
	req.Proof = strings.Repeat("f", 64)
	attempt(409) // No live generation. Never reconstruct it from a backup.
	meta, err := root.Metadata(req.Slug)
	if err != nil || meta.Revision != 1 || meta.BackupSystemID != "" {
		t.Fatal("modified unverified metadata")
	}
}

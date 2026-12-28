//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agent "supabase-manager/apps/provisioner/integration"
)

// Use the same independently pinned official snapshot as the live HA checks.
func seedStandaloneTemplate(t *testing.T, slug string) {
	t.Helper()
	root := os.Getenv("SUPABASE_MANAGER_E2E_PROJECT_ROOT")
	if !filepath.IsAbs(root) || filepath.Base(root) != "projects" ||
		!strings.HasPrefix(filepath.Base(filepath.Dir(root)), "supabase-manager-acceptance.") ||
		!strings.HasPrefix(slug, "task10-") || filepath.Base(slug) != slug {
		t.Fatal("local template fixture requires the disposable acceptance harness")
	}
	snapshot, err := agent.SelectedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	ref, digest := snapshot.Ref, snapshot.SHA256
	cache := filepath.Join(root, ".manager-template-cache", strings.ReplaceAll(ref, "/", "_"))
	files := filepath.Join(cache, "files")
	if _, err := os.Stat(cache); os.IsNotExist(err) {
		for name, data := range snapshot.Files {
			path := filepath.Join(files, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeJSON := func(path string, fields map[string]string) {
		t.Helper()
		payload, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(cache, "manifest.json")); os.IsNotExist(err) {
		writeJSON(filepath.Join(cache, "manifest.json"), map[string]string{"ref": ref, "sha256": digest})
	}
	if _, err := agent.CheckSnapshot(cache, digest); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, slug)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Only pin the requested ref. The authenticated cache above retains the
	// digest. Project metadata gains an applied digest on successful install.
	writeJSON(filepath.Join(dir, "project.json"), map[string]string{"slug": slug, "templateRef": ref})
}

func TestStandaloneTemplateCache(t *testing.T) {
	root := filepath.Join(t.TempDir(), "supabase-manager-acceptance.fixture", "projects")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUPABASE_MANAGER_E2E_PROJECT_ROOT", root)
	fixture, err := filepath.Abs("../testdata/runtime")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct{ Ref, SHA256 string }
	raw, err := os.ReadFile(filepath.Join(fixture, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SBI_TEMPLATE_SNAPSHOT", fixture)
	t.Setenv("SBI_TEMPLATE_SHA256", manifest.SHA256)
	for _, slug := range []string{"task10-a", "task10-b"} {
		seedStandaloneTemplate(t, slug)
		raw, err := os.ReadFile(filepath.Join(root, slug, "project.json"))
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]string
		if json.Unmarshal(raw, &result) != nil || result["templateRef"] != manifest.Ref {
			t.Fatal("wrong template ref")
		}
	}
}

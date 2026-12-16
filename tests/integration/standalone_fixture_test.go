//go:build integration

package integration

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Exercise the cached-template path in a disposable acceptance project. The
// normal acceptance run still resolves the current upstream release. This
// fixture is the repository's customized v0.8.0 tree, not an upstream digest.
func seedStandaloneTemplate(t *testing.T, slug string) {
	t.Helper()
	root := os.Getenv("SUPABASE_MANAGER_E2E_PROJECT_ROOT")
	if !filepath.IsAbs(root) || filepath.Base(root) != "projects" ||
		!strings.HasPrefix(filepath.Base(filepath.Dir(root)), "supabase-manager-acceptance.") ||
		!strings.HasPrefix(slug, "task10-") || filepath.Base(slug) != slug {
		t.Fatal("local template fixture requires the disposable acceptance harness")
	}
	const ref = "self-hosted/v0.8.0"
	const digest = "352fe4fcb2ee055dc5cbbc41fe2ff19087546006b7684626c26a93d2e3100037"
	cache := filepath.Join(root, ".manager-template-cache", "self-hosted_v0.8.0")
	files := filepath.Join(cache, "files")
	if _, err := os.Stat(cache); os.IsNotExist(err) {
		if err := os.CopyFS(files, os.DirFS("../../internal/templates/self-hosted-v0.8.0")); err != nil {
			t.Fatal(err)
		}
	}
	// Match officialtemplate.filesDigest and check the contents on both runs.
	tree := os.DirFS(files)
	var names []string
	if err := fs.WalkDir(tree, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			names = append(names, name)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		data, err := fs.ReadFile(tree, name)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "%s\x00%s\x00", name, data)
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != digest {
		t.Fatal("local standalone template has changed")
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
	writeJSON(filepath.Join(cache, "manifest.json"), map[string]string{"ref": ref, "sha256": digest})
	dir := filepath.Join(root, slug)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Only pin the requested ref. The authenticated cache above retains the
	// digest. Project metadata gains an applied digest on successful install.
	writeJSON(filepath.Join(dir, "project.json"), map[string]string{"slug": slug, "templateRef": ref})
}

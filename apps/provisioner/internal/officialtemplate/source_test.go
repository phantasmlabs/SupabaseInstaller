package officialtemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestNewAllowsFiveMinutesForOfficialTemplateDownloads(t *testing.T) {
	source, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if source.client.Timeout < 5*time.Minute {
		t.Fatalf("official template timeout = %s, want at least 5m", source.client.Timeout)
	}
}

func TestResolveReadsDockerFilesFromOfficialGitAPIAndCachesRelease(t *testing.T) {
	files := fixtureDockerFiles()
	server, calls := newOfficialGitServer(t, files, nil)
	defer server.Close()

	source, err := New(t.TempDir(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	source.repository, source.rawBase = server.URL, server.URL+"/raw"
	first, err := source.Resolve(context.Background(), "self-hosted/v9.8.7", false)
	if err != nil {
		t.Fatal(err)
	}
	if first.Ref != "self-hosted/v9.8.7" || len(first.SHA256) != 64 || string(first.Compose()) != "services: {}\n" {
		t.Fatalf("unexpected snapshot: %#v", first)
	}
	second, err := source.Resolve(context.Background(), "self-hosted/v9.8.7", false)
	if err != nil {
		t.Fatal(err)
	}
	if second.SHA256 != first.SHA256 {
		t.Fatalf("cached digest = %s, want %s", second.SHA256, first.SHA256)
	}
	if got := calls["/git/ref/tags/self-hosted/v9.8.7"]; got != 1 {
		t.Fatalf("tag ref requests = %d, want 1 after cache reload", got)
	}
}

func TestResolveLatestUsesGreatestOfficialSelfHostedTag(t *testing.T) {
	server, _ := newOfficialGitServer(t, fixtureDockerFiles(), []string{"self-hosted/v0.7.2", "self-hosted/v0.8.0"})
	defer server.Close()
	source, err := New(t.TempDir(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	source.repository, source.rawBase = server.URL, server.URL+"/raw"
	snapshot, err := source.Resolve(context.Background(), "self-hosted/latest", true)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Ref != "self-hosted/v0.8.0" {
		t.Fatalf("ref = %q", snapshot.Ref)
	}
}

func TestResolveVerifiesCachedFilesAndRefreshReplacesTheWholeSnapshot(t *testing.T) {
	for _, change := range []string{"changed", "missing", "extra", "symlink"} {
		t.Run(change, func(t *testing.T) {
			files := fixtureDockerFiles()
			files["docker/example.txt"] = []byte("original")
			server, calls := newOfficialGitServer(t, files, nil)
			defer server.Close()
			source, err := New(t.TempDir(), server.Client())
			if err != nil {
				t.Fatal(err)
			}
			source.repository, source.rawBase = server.URL, server.URL+"/raw"
			const ref = "self-hosted/v9.8.7"
			first, err := source.Resolve(t.Context(), ref, false)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(source.path(ref), "files", "example.txt")
			switch change {
			case "changed":
				err = os.WriteFile(path, []byte("modified"), 0o600)
			case "missing":
				err = os.Remove(path)
			case "extra":
				err = os.WriteFile(path+".extra", nil, 0o600)
			case "symlink":
				if err = os.Rename(path, path+".original"); err == nil {
					err = os.Symlink(path+".original", path)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := source.Resolve(t.Context(), ref, false); err == nil {
				t.Fatal("accepted a different cached file set")
			}
			if calls["/git/ref/tags/"+ref] != 1 {
				t.Fatal("unexpected network fallback for a corrupt cache")
			}
			if _, err := source.Resolve(t.Context(), ref, true); err != nil {
				t.Fatal(err)
			}
			repaired, err := source.Resolve(t.Context(), ref, false)
			if err != nil || repaired.SHA256 != first.SHA256 {
				t.Fatalf("refresh did not repair the cache: %v", err)
			}
		})
	}
}

func TestResolveLatestReportsGitHubRateLimitReset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "1788486814")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	source, err := New(t.TempDir(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	source.repository = server.URL
	_, err = source.Resolve(context.Background(), "self-hosted/latest", true)
	var limited *RateLimitError
	if !errors.As(err, &limited) {
		t.Fatalf("Resolve() error = %v, want RateLimitError", err)
	}
	if got := limited.Reset.UTC().Format(time.RFC3339); got != "2026-09-04T01:53:34Z" {
		t.Fatalf("rate limit reset = %s", got)
	}
}

func fixtureDockerFiles() map[string][]byte {
	return map[string][]byte{
		"docker/docker-compose.yml":       []byte("services: {}\n"),
		"docker/.env.example":             []byte("POSTGRES_PASSWORD=example\n"),
		"docker/volumes/db/_supabase.sql": []byte("select 1;\n"),
	}
}

func newOfficialGitServer(t *testing.T, files map[string][]byte, latestRefs []string) (*httptest.Server, map[string]int) {
	t.Helper()
	const commitSHA = "1111111111111111111111111111111111111111"
	const treeSHA = "2222222222222222222222222222222222222222"
	const tagSHA = "3333333333333333333333333333333333333333"
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	blobSHA := make(map[string]string, len(files))
	for index, name := range names {
		blobSHA[fmt.Sprintf("%040x", index+1)] = name
	}
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls[r.URL.Path]++
		switch r.URL.Path {
		case "/git/matching-refs/tags/self-hosted/":
			refs := make([]map[string]string, 0, len(latestRefs))
			for _, ref := range latestRefs {
				refs = append(refs, map[string]string{"ref": "refs/tags/" + ref})
			}
			_ = json.NewEncoder(w).Encode(refs)
		case "/git/ref/tags/self-hosted/v9.8.7", "/git/ref/tags/self-hosted/v0.8.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": tagSHA, "type": "tag"}})
		case "/git/tags/" + tagSHA:
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": commitSHA, "type": "commit"}})
		case "/git/commits/" + commitSHA:
			_ = json.NewEncoder(w).Encode(map[string]any{"tree": map[string]string{"sha": treeSHA}})
		case "/git/trees/" + treeSHA:
			if r.URL.Query().Get("recursive") != "1" {
				t.Fatalf("recursive = %q", r.URL.Query().Get("recursive"))
			}
			entries := make([]map[string]any, 0, len(files))
			for sha, path := range blobSHA {
				entries = append(entries, map[string]any{"path": path, "type": "blob", "sha": sha, "size": len(files[path])})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"truncated": false, "tree": entries})
		default:
			if name := strings.TrimPrefix(r.URL.Path, "/raw/"+commitSHA+"/"); name != r.URL.Path {
				if content, ok := files[name]; ok {
					_, _ = w.Write(content)
					return
				}
			}
			t.Fatalf("unexpected request %s", r.URL)
		}
	}))
	return server, calls
}

func TestSelectedSnapshotRequiresTrustedDigest(t *testing.T) {
	root := t.TempDir()
	source, err := New(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"docker-compose.yml": []byte("services: {}"), ".env.example": []byte("A=B"), "volumes/db/_supabase.sql": []byte("SELECT 1;")}
	snapshot := Snapshot{Ref: "self-hosted/v1.2.3", Files: files, SHA256: filesDigest(files)}
	if err := source.store(snapshot); err != nil {
		t.Fatal(err)
	}
	dir := source.path(snapshot.Ref)
	t.Setenv("SBI_TEMPLATE_SNAPSHOT", dir)
	t.Setenv("SBI_TEMPLATE_SHA256", strings.Repeat("0", 64))
	if _, err := SelectedSnapshot(); err == nil {
		t.Fatal("wrong external digest accepted")
	}
	t.Setenv("SBI_TEMPLATE_SHA256", snapshot.SHA256)
	if _, err := SelectedSnapshot(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "files", ".env.example"), []byte("A=C"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := SelectedSnapshot(); err == nil {
		t.Fatal("modified cache accepted")
	}
}

func TestVisitCachedRejectsCorruptionAndLinks(t *testing.T) {
	dir := t.TempDir()
	source, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for path, data := range fixtureDockerFiles() {
		files[strings.TrimPrefix(path, "docker/")] = data
	}
	for _, ref := range []string{"self-hosted/v1.0.0", "self-hosted/v1.1.0"} {
		if err := source.store(Snapshot{Ref: ref, Files: files, SHA256: filesDigest(files)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(source.path("self-hosted/v1.1.0"), "files", "docker-compose.yml"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source.path("self-hosted/v1.0.0"), source.path("self-hosted/v1.2.0")); err != nil {
		t.Fatal(err)
	}
	count := 0
	err = source.VisitCached(func(got map[string][]byte) {
		if !MatchesDigest(got, filesDigest(files)) {
			t.Fatal("unverified release")
		}
		count++
	})
	if err != nil || count != 1 {
		t.Fatalf("visited %d: %v", count, err)
	}
}

func TestCacheRejectsTagReplacement(t *testing.T) {
	server, _ := newOfficialGitServer(t, fixtureDockerFiles(), nil)
	defer server.Close()
	source, err := New(t.TempDir(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	source.repository, source.rawBase = server.URL, server.URL+"/raw"
	snapshot, err := source.Resolve(t.Context(), "self-hosted/v9.8.7", false)
	if err != nil {
		t.Fatal(err)
	}
	changed := snapshot
	changed.Commit = "0000000000000000000000000000000000000000"
	if err := source.store(changed); err == nil {
		t.Fatal("accepted changed commit")
	}
	changed = snapshot
	changed.Files["docker-compose.yml"] = []byte("changed")
	changed.SHA256 = filesDigest(changed.Files)
	if err := source.store(changed); err == nil {
		t.Fatal("accepted changed content")
	}
	current, err := source.load(snapshot.Ref)
	if err != nil || current.SHA256 != snapshot.SHA256 || current.Commit != snapshot.Commit {
		t.Fatal("lost prior cache", err)
	}
}

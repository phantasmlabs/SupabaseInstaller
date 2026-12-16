package projectfs

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestStageFunctionReleaseClassifiesInvalidZIPAsArchiveIngestion(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewBufferString("invalid-zip-sentinel"))
	var ingestion *ArchiveIngestionError
	if err == nil || !errors.As(err, &ingestion) {
		t.Fatalf("StageFunctionRelease() error = %v, want classified invalid ZIP failure", err)
	}
}

func TestStageFunctionReleaseRejectsUnrelatedEnclosingDirectory(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archive := zipFixture(t, map[string]string{"project/index.ts": "Deno.serve(() => new Response('ok'))"})
	if _, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(archive)); err == nil {
		t.Fatal("StageFunctionRelease() succeeded, want root index rejection")
	}
}

func TestStageFunctionReleaseReportsArchiveEntriesWhenIndexIsMissing(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{
		"src/main.ts": "export default {}",
		"README.md":   "not an edge function entrypoint",
	})))
	if err == nil || !strings.Contains(err.Error(), "src/main.ts") {
		t.Fatalf("StageFunctionRelease() error = %v, want archive entry diagnostic", err)
	}
}

func TestStageFunctionReleaseAcceptsNamedEnclosingDirectory(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{
		"demo/":            "",
		"demo/index.ts":    "Deno.serve(() => new Response('ok'))",
		"demo/lib/tool.ts": "export const x = 1",
	})))
	if err != nil {
		t.Fatalf("StageFunctionRelease() error = %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(stage.path, "index.ts")); err != nil || string(body) == "" {
		t.Fatalf("normalized index = %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(stage.path, "demo", "index.ts")); !os.IsNotExist(err) {
		t.Fatalf("nested index still exists: %v", err)
	}
}

func TestStageFunctionReleaseIgnoresMacOSArchiveMetadata(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{
		"demo/index.ts":   "Deno.serve(() => new Response('ok'))",
		"__MACOSX/._demo": "AppleDouble metadata",
		"demo/.DS_Store":  "Finder metadata",
	})))
	if err != nil {
		t.Fatalf("StageFunctionRelease() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(stage.path, "index.ts")); err != nil {
		t.Fatalf("normalized index = %v", err)
	}
	if _, err := os.Stat(filepath.Join(stage.path, "__MACOSX")); !os.IsNotExist(err) {
		t.Fatalf("macOS metadata extracted: %v", err)
	}
}

func TestStageFunctionReleaseAcceptsSupabaseFunctionsDirectory(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{
		"supabase/functions/demo/index.ts":   "Deno.serve(() => new Response('ok'))",
		"supabase/functions/demo/deno.json":  "{}",
		"supabase/functions/other/README.md": "not part of archive",
	})))
	if err == nil {
		t.Fatal("StageFunctionRelease() succeeded with unrelated function directory")
	}
	stage, err = root.StageFunctionRelease("bee", "demo", "operation-2", bytes.NewReader(zipFixture(t, map[string]string{
		"supabase/":                         "",
		"supabase/functions/":               "",
		"supabase/functions/demo/":          "",
		"supabase/functions/demo/index.ts":  "Deno.serve(() => new Response('ok'))",
		"supabase/functions/demo/deno.json": "{}",
	})))
	if err != nil {
		t.Fatalf("StageFunctionRelease() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(stage.path, "index.ts")); err != nil {
		t.Fatalf("normalized index = %v", err)
	}
}

func TestStageFunctionReleaseAcceptsProjectWrappedSupabaseDirectory(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{
		"my-project/supabase/functions/demo/index.ts": "Deno.serve(() => new Response('ok'))",
	})))
	if err != nil {
		t.Fatalf("StageFunctionRelease() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(stage.path, "index.ts")); err != nil {
		t.Fatalf("normalized index = %v", err)
	}
}

func TestActivateFunctionReleaseCreatesCurrentPointer(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{"index.ts": "one"})))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.ActivateFunctionRelease("bee", "demo", stage); err != nil {
		t.Fatalf("ActivateFunctionRelease() error = %v", err)
	}
	current, err := root.FunctionCurrentPath("bee", "demo")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(current)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("current function = %v, %v; want regular directory", info, err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("current function mode = %o, want 755", info.Mode().Perm())
	}
	if body, err := os.ReadFile(filepath.Join(current, "index.ts")); err != nil || string(body) != "one" {
		t.Fatalf("current index = %q, %v", body, err)
	}
	if info, err := os.Stat(filepath.Join(current, "index.ts")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("current index mode = %v, %v; want 644", info, err)
	}
}

func TestRollbackFunctionReleaseRestoresPreviousRelease(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{"index.ts": "one"})))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.ActivateFunctionRelease("bee", "demo", first); err != nil {
		t.Fatal(err)
	}
	second, err := root.StageFunctionRelease("bee", "demo", "operation-2", bytes.NewReader(zipFixture(t, map[string]string{"index.ts": "two"})))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.ActivateFunctionRelease("bee", "demo", second); err != nil {
		t.Fatal(err)
	}
	if _, err := root.RollbackFunctionRelease("bee", "demo", "operation-3"); err != nil {
		t.Fatalf("RollbackFunctionRelease() error = %v", err)
	}
	current, err := root.FunctionCurrentPath("bee", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(current, "index.ts")); err != nil || string(body) != "one" {
		t.Fatalf("current index = %q, %v", body, err)
	}
}

func TestActivateFunctionReleaseRepairsLegacySymlink(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archive := zipFixture(t, map[string]string{"index.ts": "legacy"})
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.ActivateFunctionRelease("bee", "demo", stage); err != nil {
		t.Fatal(err)
	}
	project, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	functionsRoot := filepath.Join(project, "volumes", "functions")
	current := filepath.Join(functionsRoot, "demo")
	managerDir := filepath.Join(functionsRoot, ".manager", "demo")
	releases := filepath.Join(managerDir, "releases")
	state, err := readManagedFunctionState(releases)
	if err != nil || state.Current == nil {
		t.Fatalf("read state = %#v, %v", state, err)
	}
	if err := os.RemoveAll(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(".manager", "demo", "releases", state.Current.SHA256), current); err != nil {
		t.Fatal(err)
	}
	retry, err := root.StageFunctionRelease("bee", "demo", "operation-2", bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.ActivateFunctionRelease("bee", "demo", retry); err != nil {
		t.Fatalf("repair activation = %v", err)
	}
	info, err := os.Lstat(current)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("repaired current = %v, %v; want regular directory", info, err)
	}
	if body, err := os.ReadFile(filepath.Join(current, "index.ts")); err != nil || string(body) != "legacy" {
		t.Fatalf("repaired index = %q, %v", body, err)
	}
}

func TestDeleteFunctionRemovesMaterializedCurrentDirectory(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{"index.ts": "one"})))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.ActivateFunctionRelease("bee", "demo", stage); err != nil {
		t.Fatal(err)
	}
	current, err := root.FunctionCurrentPath("bee", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.DeleteFunction("bee", "demo"); err != nil {
		t.Fatalf("DeleteFunction() error = %v", err)
	}
	if _, err := os.Lstat(current); !os.IsNotExist(err) {
		t.Fatalf("current function = %v, want removed", err)
	}
}

func TestStartupRepairsLegacyFunctionSymlink(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(zipFixture(t, map[string]string{"index.ts": "one"})))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.ActivateFunctionRelease("bee", "demo", stage); err != nil {
		t.Fatal(err)
	}
	project, err := root.ProjectPath("bee")
	if err != nil {
		t.Fatal(err)
	}
	functionsRoot := filepath.Join(project, "volumes", "functions")
	current := filepath.Join(functionsRoot, "demo")
	state, err := readManagedFunctionState(filepath.Join(functionsRoot, ".manager", "demo", "releases"))
	if err != nil || state.Current == nil {
		t.Fatalf("read state = %#v, %v", state, err)
	}
	if err := os.RemoveAll(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(".manager", "demo", "releases", state.Current.SHA256), current); err != nil {
		t.Fatal(err)
	}
	if err := root.repairLegacyFunctionDirectoriesAtStartup(); err != nil {
		t.Fatalf("startup repair = %v", err)
	}
	info, err := os.Lstat(current)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("startup repaired current = %v, %v; want regular directory", info, err)
	}
}

func TestListFunctionsReturnsCurrentAndPreviousRelease(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, release := range []struct{ operation, body string }{{"operation-1", "one"}, {"operation-2", "two"}} {
		stage, err := root.StageFunctionRelease("bee", "demo", release.operation, bytes.NewReader(zipFixture(t, map[string]string{"index.ts": release.body})))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := root.ActivateFunctionRelease("bee", "demo", stage); err != nil {
			t.Fatal(err)
		}
	}
	functions, err := root.ListFunctions("bee")
	if err != nil || len(functions) != 1 || functions[0].Name != "demo" || functions[0].Current == nil || functions[0].Previous == nil {
		t.Fatalf("ListFunctions() = %#v, %v", functions, err)
	}
}

func TestStageFunctionReleaseRejectsTraversal(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archive := zipFixture(t, map[string]string{"index.ts": "ok", "../outside.ts": "bad"})
	if _, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(archive)); err == nil {
		t.Fatal("StageFunctionRelease() succeeded, want traversal rejection")
	}
}

func TestStageFunctionReleaseStagesValidArchiveWithoutLivePointer(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archive := zipFixture(t, map[string]string{"index.ts": "Deno.serve(() => new Response('ok'))", "lib/tool.ts": "export const x = 1"})
	stage, err := root.StageFunctionRelease("bee", "demo", "operation-1", bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("StageFunctionRelease() error = %v", err)
	}
	if stage.SHA256 == "" {
		t.Fatal("stage SHA256 is empty")
	}
	if _, err := root.FunctionCurrentPath("bee", "demo"); err == nil {
		t.Fatal("live pointer exists before activation")
	}
}

func zipFixture(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, body := range files {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestFunctionArchiveLayoutsProduceTheSameRelease(t *testing.T) {
	for _, name := range []string{"demo", "deliver-events", "fn2026"} {
		for _, prefix := range []string{"", name + "/", "supabase/functions/" + name + "/", "workspace/supabase/functions/" + name + "/"} {
			t.Run(name+"/"+prefix, func(t *testing.T) {
				root, err := New(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				payload := map[string]string{
					"index.ts":    "export const entry = 'fixture'",
					"lib/util.ts": "export const value = 42",
				}
				for _, metadata := range []bool{false, true} {
					archive := make(map[string]string)
					for path, body := range payload {
						archive[prefix+path] = body
					}
					op := "plain"
					if metadata {
						op = "with-metadata"
						archive["__MACOSX/._metadata"] = "AppleDouble"
						archive[prefix+".DS_Store"] = "Finder"
					}
					stage, err := root.StageFunctionRelease("bee", name, op, bytes.NewReader(zipFixture(t, archive)))
					if err != nil {
						t.Fatal(err)
					}
					files := make(map[string]string)
					if err := filepath.WalkDir(stage.path, func(path string, entry os.DirEntry, err error) error {
						if err != nil || entry.IsDir() {
							return err
						}
						rel, err := filepath.Rel(stage.path, path)
						if err != nil {
							return err
						}
						body, err := os.ReadFile(path)
						if err == nil {
							files[filepath.ToSlash(rel)] = string(body)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					if len(files) != len(payload) {
						t.Fatalf("extracted files = %v, want %v", files, payload)
					}
					for path, body := range payload {
						if files[path] != body {
							t.Errorf("%s = %q, want %q", path, files[path], body)
						}
					}
				}
			})
		}
	}
}

func TestFunctionArchiveDiagnosticsIdentifyMissingEntry(t *testing.T) {
	for _, file := range []string{"main.ts", "src/server.ts", "docs/README.md"} {
		root, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		_, err = root.StageFunctionRelease("bee", "demo", "diagnostic", bytes.NewReader(zipFixture(t, map[string]string{
			file: "fixture content",
		})))
		var ingestion *ArchiveIngestionError
		if !errors.As(err, &ingestion) || !strings.Contains(err.Error(), file) {
			t.Fatalf("error for %q = %v, want a classified archive error naming the entry", file, err)
		}
	}
}

func FuzzFunctionArchiveStreamPreservesBytesAndRejectsCorruption(f *testing.F) {
	f.Add([]byte("Deno.serve(() => new Response('ok'))"), uint16(1))
	f.Add([]byte{0, 1, 255}, uint16(32768))
	f.Fuzz(func(t *testing.T, entry []byte, chunk uint16) {
		if len(entry) == 0 || len(entry) > 64<<10 {
			return
		}
		root, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		var archive bytes.Buffer
		writer := zip.NewWriter(&archive)
		index, err := writer.CreateHeader(&zip.FileHeader{Name: "supabase/functions/demo/index.ts", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := index.Write(entry); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		chunks := func() io.Reader {
			return archiveChunkReader{reader: bytes.NewReader(archive.Bytes()), size: 1 + int(chunk)}
		}
		stage, err := root.StageFunctionRelease("bee", "demo", "valid", chunks())
		if err != nil || stage.SHA256 != fmt.Sprintf("%x", sha256.Sum256(archive.Bytes())) {
			t.Fatalf("stage = %#v, error = %v", stage, err)
		}
		if contents, err := os.ReadFile(filepath.Join(stage.path, "index.ts")); err != nil || !bytes.Equal(contents, entry) {
			t.Fatalf("staged content differs or is unreadable: %v", err)
		}
		reader, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
		if err != nil {
			t.Fatal(err)
		}
		offset, err := reader.File[0].DataOffset()
		if err != nil {
			t.Fatal(err)
		}
		archive.Bytes()[offset+int64(int(chunk)%len(entry))] ^= 1
		_, err = root.StageFunctionRelease("bee", "demo", "corrupt", chunks())
		var ingestion *ArchiveIngestionError
		if !errors.As(err, &ingestion) || !errors.Is(err, zip.ErrChecksum) {
			t.Fatalf("corrupt archive error = %v, want classified checksum error", err)
		}
		if staged, err := os.ReadDir(filepath.Dir(stage.path)); err != nil || len(staged) != 1 || staged[0].Name() != filepath.Base(stage.path) {
			t.Fatalf("stages after failed upload = %v, %v", staged, err)
		}
		if _, err := root.FunctionCurrentPath("bee", "demo"); !os.IsNotExist(err) {
			t.Fatalf("live path after staging = %v, want missing", err)
		}
		if files, err := filepath.Glob(filepath.Join(root.BasePath(), ".function-upload-*")); err != nil || len(files) != 0 {
			t.Fatalf("archive spool leaked: %v, %v", files, err)
		}
	})
}

type archiveChunkReader struct {
	reader io.Reader
	size   int
}

func (r archiveChunkReader) Read(p []byte) (int, error) {
	return r.reader.Read(p[:min(len(p), r.size)])
}

func TestFunctionArchiveStreamEnforcesSizeLimits(t *testing.T) {
	root, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, extra := range []int64{0, 1} {
		_, err := root.StageFunctionRelease("bee", "demo", "raw-limit", io.LimitReader(archiveZeros{}, contracts.MaxFunctionArchiveBytes+extra))
		if extra == 0 && !errors.Is(err, zip.ErrFormat) || extra == 1 && (err == nil || !strings.Contains(err.Error(), "function archive exceeds 25 MiB")) {
			t.Fatalf("raw limit plus %d: %v", extra, err)
		}
	}
	for _, perEntry := range []bool{false, true} {
		var archive bytes.Buffer
		writer := zip.NewWriter(&archive)
		for i := range 5 {
			name := fmt.Sprintf("file%d.bin", i)
			size := int64(maxFunctionFileBytes)
			if i == 0 {
				name = "index.ts"
				if perEntry {
					size++
				}
			}
			if i == 4 {
				size = 1
			}
			entry, err := writer.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.CopyN(entry, archiveZeros{}, size); err != nil {
				t.Fatal(err)
			}
			if perEntry {
				break
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		_, err := root.StageFunctionRelease("bee", "demo", "extract-limit", &archive)
		var ingestion *ArchiveIngestionError
		want := "function archive exceeds 100 MiB when extracted"
		if perEntry {
			want = "function archive file exceeds 25 MiB"
		}
		if !errors.As(err, &ingestion) || err.Error() != want {
			t.Fatalf("limit error = %v, want classified %q", err, want)
		}
	}
}

type archiveZeros struct{}

func (archiveZeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

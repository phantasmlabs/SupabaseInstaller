package dbbackup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

const (
	pointVersion = "11111111-2222-4333-8444-555555555555"
	fixtureBody  = "recovered-local-object"
	liveCode     = "Deno.serve(() => new Response('second-release'));"
	oldCode      = "Deno.serve(() => new Response('first-release'));"
	privateValue = "fixture-function-secret-never-public"
)

func fixtureWrite(t *testing.T, name, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func fixtureAssets(t *testing.T, dir string, req contracts.DatabaseBackupRequest) string {
	t.Helper()
	template := map[string]string{"docker-compose.yml": "services: {}\n", ".env.example": "TEST_KEY=\n", "volumes/db/_supabase.sql": "-- template sql", "volumes/functions/main/index.ts": "// test dispatcher"}
	keys := []string{}
	for k := range template {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		io.WriteString(h, k+"\x00"+template[k]+"\x00")
		fixtureWrite(t, filepath.Join(dir, templatePrefix, k), template[k])
	}
	sha := hex.EncodeToString(h.Sum(nil))
	m := projectfs.Metadata{ProjectID: req.ProjectID, Slug: req.Slug, Revision: req.Revision, TemplateRef: "self-hosted/v0.8.0", TemplateSHA256: sha}
	m.Configuration.Revision = req.Revision
	m.Configuration.Services.Database = true
	m.Configuration.Services.Storage = true
	m.Configuration.Services.Functions = true
	m.Configuration.Functions.Variables = []contracts.FunctionVariable{{Name: "MY_VAR", ValueSet: true}}
	m.Configuration.Storage.Backend = contracts.StorageBackendLocal
	raw, _ := json.Marshal(m)
	fixtureWrite(t, filepath.Join(dir, "project.json"), string(raw))
	rt := filepath.Join(dir, runtimePrefix, "generation-1")
	fixtureWrite(t, filepath.Join(rt, "docker-compose.yml"), "services: {}\n")
	fixtureWrite(t, filepath.Join(rt, ".env"), "STORAGE_BACKEND=file\nSTORAGE_LOCAL_PATH=/var/lib/storage\nSTORAGE_TENANT_ID="+req.ProjectID+"\nGLOBAL_S3_BUCKET=stub\nPOSTGRES_PASSWORD=temporary\n")
	fixtureWrite(t, filepath.Join(rt, ".env.functions"), "MY_VAR="+privateValue+"\n")
	if err := os.Symlink("generations/generation-1", filepath.Join(dir, ".manager-runtime/current")); err != nil {
		t.Fatal(err)
	}
	fixtureWrite(t, filepath.Join(dir, functionPrefix, "main/index.ts"), template["volumes/functions/main/index.ts"])
	if err := os.MkdirAll(filepath.Join(dir, storagePrefix), 0700); err != nil {
		t.Fatal(err)
	}
	root, err := projectfs.New(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for i, code := range []string{oldCode, liveCode} {
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		dst, err := w.Create("index.ts")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(dst, code); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		stage, err := root.StageFunctionRelease(req.Slug, "demo", []string{"old", "new"}[i], &buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = root.ActivateFunctionRelease(req.Slug, "demo", stage); err != nil {
			t.Fatal(err)
		}
	}
	return sha
}

func fixtureRow() storageRow {
	n := int64(len(fixtureBody))
	sum := md5.Sum([]byte(fixtureBody))
	return storageRow{Bucket: "media", Name: "folder/bee.txt", Version: pointVersion, Size: &n, ETag: `"` + hex.EncodeToString(sum[:]) + `"`, MIME: "text/plain", Cache: "max-age=123"}
}

type pointTestEngine struct {
	*testEngine
	rows []storageRow
}

func (e *pointTestEngine) verifyCatalog(ctx context.Context, b contracts.DatabaseBackup, r io.Reader, c *pointCatalog) error {
	if err := e.Verify(ctx, b, r, true); err != nil {
		return err
	}
	if p := c.identity; p != nil && e.jwt != "" {
		digest := sha256.Sum256([]byte(p.nonce + ":" + e.jwt))
		if !p.match(hex.EncodeToString(digest[:]) + "|-") {
			return ErrVerification
		}
	}
	for _, row := range e.rows {
		if err := c.match(row); err != nil {
			return err
		}
	}
	return nil
}

type pointFixture struct {
	repo                  *Repository
	engine                *pointTestEngine
	req                   contracts.DatabaseBackupRequest
	dir, object, template string
}

func newPointFixture(t *testing.T) pointFixture {
	t.Helper()
	r, base, _, req := repositoryFixture(t)
	req.Scope = contracts.BackupScopeLocal
	engine := &pointTestEngine{testEngine: base, rows: []storageRow{fixtureRow()}}
	r.engine = engine
	dir := filepath.Join(t.TempDir(), req.Slug)
	sha := fixtureAssets(t, dir, req)
	keys := fixtureSigningKeys(t, false)
	base.jwt = keys.JWTSecret
	_, _, out := renderedFixture(t, req, keys)
	fixtureWrite(t, filepath.Join(dir, ".manager-runtime/current/.env"), out.Env)
	obj := filepath.Join(dir, storagePrefix, "stub", req.ProjectID, "media/folder/bee.txt", pointVersion)
	fixtureWrite(t, obj, fixtureBody)
	for name, value := range map[string]string{"content-type": "text/plain", "cache-control": "max-age=123"} {
		if err := unix.Setxattr(obj, "user.supabase."+name, []byte(value), 0); err != nil {
			t.Fatal(err)
		}
	}
	return pointFixture{r, engine, req, dir, obj, sha}
}
func (f pointFixture) capture(t *testing.T) (contracts.DatabaseBackup, error) {
	t.Helper()
	return f.repo.Create(t.Context(), f.req, f.dir, f.template, false)
}

func checkFixtureFunctions(t *testing.T, extracted string, invoke func(string)) {
	t.Helper()
	assert := func(name, want string) {
		data, err := os.ReadFile(filepath.Join(extracted, name))
		if err != nil || string(data) != want {
			t.Fatalf("recovered %s mismatch", name)
		}
	}
	assert(".manager-runtime/current/.env.functions", "MY_VAR="+privateValue+"\n")
	assert(functionPrefix+"demo/index.ts", liveCode)
	if invoke != nil {
		invoke("second-release")
	}
	root, err := projectfs.New(filepath.Dir(extracted))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err = root.RollbackFunctionRelease(filepath.Base(extracted), "demo", "recovery-check"); err != nil {
		t.Fatal(err)
	}
	assert(functionPrefix+"demo/index.ts", oldCode)
	if invoke != nil {
		invoke("first-release")
	}
}

func TestLocalPointRecoveryAndIsolation(t *testing.T) {
	f := newPointFixture(t)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	if b.Assets.Objects != 1 || b.Assets.Functions != 1 || b.Assets.ObjectBytes != int64(len(fixtureBody)) || !b.Assets.Valid() {
		t.Fatalf("bad totals: %+v", b.Assets)
	}
	for _, name := range []string{pointArtifact, manifest} {
		raw, err := os.ReadFile(filepath.Join(f.repo.root, b.BackupID, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{privateValue, fixtureBody, liveCode, oldCode, "folder/bee.txt"} {
			if bytes.Contains(raw, []byte(v)) {
				t.Fatal("public file disclosed project data")
			}
		}
	}
	if err = os.RemoveAll(f.dir); err != nil {
		t.Fatal(err)
	}
	found, err := f.repo.Create(t.Context(), f.req, "", "", true)
	if err != nil || b != found || f.engine.captures != 1 {
		t.Fatal("restart recaptured or lost the coordinated point")
	}
	if _, err = f.repo.ArchiveWAL(t.Context(), "", b.BackupID, "enable"); err == nil {
		t.Fatal("enabled WAL on discrete assets")
	}
	if _, err = f.repo.VerifyWAL(t.Context(), b.BackupID, &RecoveryTarget{LSN: b.EndLSN}); err == nil {
		t.Fatal("accepted a WAL replay target on a discrete point")
	}
	base := f.req
	base.Scope = ""
	if _, err = f.repo.Create(t.Context(), base, "", "", true); err == nil {
		t.Fatal("accepted a mismatched scope")
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(parent, "bee")
	link := filepath.Join(parent, "redirect")
	if err = os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	repository, err := filepath.EvalSymlinks(f.repo.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"relative", filepath.Join(link, "bee"), filepath.Join(repository, "nested")} {
		if _, err = f.repo.ExtractPoint(t.Context(), b.BackupID, path); err == nil {
			t.Fatal("unsafe extraction path accepted")
		}
	}
	if _, err = f.repo.ExtractPoint(t.Context(), b.BackupID, dest); err != nil {
		t.Fatal(err)
	}
	if _, err = f.repo.ExtractPoint(t.Context(), b.BackupID, dest); err == nil {
		t.Fatal("overwrote existing directory")
	}
	checkFixtureFunctions(t, dest, nil)
	raw, err := os.ReadFile(filepath.Join(dest, storagePrefix, "stub", b.ProjectID, "media/folder/bee.txt", pointVersion))
	if err != nil || string(raw) != fixtureBody {
		t.Fatal("missing object bytes")
	}
	file := filepath.Join(f.repo.root, b.BackupID, pointArtifact)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	if err = os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(parent, "bad")
	if _, err = f.repo.ExtractPoint(t.Context(), b.BackupID, bad); err == nil {
		t.Fatal("accepted corrupt assets")
	}
	if _, err = os.Lstat(bad); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published invalid assets")
	}
}

func TestLocalPointRejectsMixedArchives(t *testing.T) {
	f := newPointFixture(t)
	a, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	f.req.BackupID = "other-point"
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	// Even substituting the correct ciphertext digest and size must not
	// detach the private archive from its original identity and database.
	dir := filepath.Join(f.repo.root, b.BackupID)
	mixed := a
	mixed.Assets = b.Assets
	if _, _, err = f.repo.readPoint(t.Context(), dir, mixed, nil, nil); err == nil {
		t.Fatal("local archive opened for another point")
	}
	mixed = b
	mixed.SHA256 = strings.Repeat("d", 64)
	if _, _, err = f.repo.readPoint(t.Context(), dir, mixed, nil, nil); err == nil {
		t.Fatal("local archive opened for another database hash")
	}
}

func TestLocalPointCatalogStream(t *testing.T) {
	const empty = "SBI_POINT|objects\nSBI_POINT|end\n"
	const absent = "SBI_POINT|absent\nSBI_POINT|end\n"
	for _, tc := range []struct {
		input         string
		storage       bool
		process, want error
	}{
		{empty, true, nil, nil},
		{absent, false, nil, nil},
		{absent, true, nil, ErrPointCatalog},
		{"", true, ErrVerification, ErrVerification},
		{"SBI_POINT|objects\n", true, nil, ErrPointCatalog},
		{empty + empty, true, nil, ErrPointCatalog},
		{empty + "SBI_POINT|", true, nil, ErrPointCatalog},
		{"SBI_POINT|objects\nSBI_POINT|{}\nSBI_POINT|end\n", true, nil, ErrPointCatalog},
		{strings.Repeat("x", (1<<20)+1) + "\n" + empty, true, nil, ErrPointCatalog},
	} {
		w := &pointLines{catalog: &pointCatalog{storage: tc.storage}}
		for i := 0; i < len(tc.input); {
			chunk := tc.input[i:min(i+11, len(tc.input))]
			n, err := w.Write([]byte(chunk))
			if err != nil || n != len(chunk) {
				t.Fatal("failed to drain verifier")
			}
			i += n
		}
		if got := w.verified(tc.process); !errors.Is(got, tc.want) {
			t.Fatalf("catalog %.40q got %v want %v", tc.input, got, tc.want)
		}
	}
}

func TestLocalPointRejectsInconsistentAssets(t *testing.T) {
	for _, name := range []string{"changed", "deleted", "stale-metadata", "orphan", "missing", "wrong-version", "wrong-size", "wrong-content", "wrong-attr", "bad-etag", "changed-live", "missing-rollback", "missing-env", "duplicate-env", "active", "template", "pointer", "link", "hardlink", "s3", "rotation", "disabled"} {
		t.Run(name, func(t *testing.T) {
			f := newPointFixture(t)
			releases := filepath.Join(f.dir, functionPrefix, ".manager/demo/releases")
			switch name {
			case "changed":
				f.engine.beforeCapture = func() { fixtureWrite(t, f.object, "overwritten") }
			case "deleted":
				f.engine.beforeCapture = func() {
					if err := os.Remove(f.object); err != nil {
						t.Fatal(err)
					}
				}
			case "stale-metadata":
				f.engine.beforeCapture = func() { fixtureWrite(t, filepath.Join(f.dir, ".manager-runtime/current/.env.functions"), "other") }
			case "orphan":
				f.engine.rows = nil
			case "missing":
				if err := os.Remove(f.object); err != nil {
					t.Fatal(err)
				}
			case "wrong-version":
				f.engine.rows[0].Version = "different"
			case "wrong-size":
				*f.engine.rows[0].Size = 0
			case "wrong-content":
				fixtureWrite(t, f.object, strings.Repeat("x", len(fixtureBody)))
			case "wrong-attr":
				f.engine.rows[0].Cache = "no-cache"
			case "bad-etag":
				f.engine.rows[0].ETag += `"`
			case "missing-env":
				fixtureWrite(t, filepath.Join(f.dir, ".manager-runtime/current/.env.functions"), "OTHER=example\n")
			case "duplicate-env":
				fixtureWrite(t, filepath.Join(f.dir, ".manager-runtime/current/.env.functions"), "MY_VAR=one\nMY_VAR=two\n")
			case "changed-live":
				fixtureWrite(t, filepath.Join(f.dir, functionPrefix, "demo/index.ts"), "drift")
			case "missing-rollback":
				var state pointReleases
				data, _ := os.ReadFile(filepath.Join(releases, "state.json"))
				if json.Unmarshal(data, &state) != nil || state.Previous == nil {
					t.Fatal("fixture missing previous")
				}
				if err := os.Remove(filepath.Join(releases, state.Previous.SHA256, "index.ts")); err != nil {
					t.Fatal(err)
				}
			case "active":
				fixtureWrite(t, filepath.Join(f.dir, functionPrefix, ".manager/demo/active"), strings.Repeat("0", 64))
			case "template":
				fixtureWrite(t, filepath.Join(f.dir, templatePrefix, "docker-compose.yml"), "tampered")
			case "pointer":
				if err := os.Remove(filepath.Join(f.dir, ".manager-runtime/current")); err != nil {
					t.Fatal(err)
				}
			case "link":
				if err := os.Symlink(f.object, filepath.Join(f.dir, functionPrefix, "link")); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(f.object, filepath.Join(f.dir, functionPrefix, "alias")); err != nil {
					t.Fatal(err)
				}
			default:
				file := filepath.Join(f.dir, "project.json")
				var meta projectfs.Metadata
				data, _ := os.ReadFile(file)
				if err := json.Unmarshal(data, &meta); err != nil {
					t.Fatal(err)
				}
				if name == "rotation" {
					meta.Rotation = &projectfs.RotationJournal{Phase: "preparing"}
				} else if name == "disabled" {
					meta.Configuration.Services.Storage = false
				} else {
					meta.Configuration.Storage.Backend = contracts.StorageBackendS3
				}
				data, _ = json.Marshal(meta)
				fixtureWrite(t, file, string(data))
			}
			if _, err := f.capture(t); err == nil {
				t.Fatalf("accepted %s", name)
			}
			if _, err := os.Stat(filepath.Join(f.repo.root, f.req.BackupID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published inconsistent point")
			}
		})
	}
}

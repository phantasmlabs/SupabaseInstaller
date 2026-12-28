package dbbackup

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

func TestInstallerR2Mirror(t *testing.T) {
	f := newPointFixture(t)
	f.repo.engine = enrolledEngine{f.engine}
	ctx := t.Context()
	data, err := os.ReadFile(filepath.Join(f.dir, "project.json"))
	var m projectfs.Metadata
	if err != nil || json.Unmarshal(data, &m) != nil {
		t.Fatal(err)
	}
	account := strings.Repeat("e", 32)
	m.BackupSystemID = "8652944"
	m.Configuration.Storage = contracts.StorageConfig{Backend: contracts.StorageBackendR2, AccountID: account, AccessKeyID: "fixture-access", SecretAccessKeySet: true, Bucket: "fixture-bucket"}
	raw, _ := json.Marshal(m)
	fixtureWrite(t, filepath.Join(f.dir, "project.json"), string(raw))
	envPath := filepath.Join(f.dir, ".manager-runtime/current/.env")
	env, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	pairs := map[string]string{"STORAGE_TENANT_ID": m.ProjectID, "STORAGE_BACKEND": "s3", "GLOBAL_S3_BUCKET": "fixture-bucket", "GLOBAL_S3_ENDPOINT": "https://" + account + ".r2.cloudflarestorage.com",
		"GLOBAL_S3_FORCE_PATH_STYLE": "true", "REGION": "auto", "AWS_ACCESS_KEY_ID": "fixture-access", "AWS_SECRET_ACCESS_KEY": "fixture-private"}
	lines := strings.Split(string(env), "\n")
	for i, line := range lines {
		k, _, _ := strings.Cut(line, "=")
		if value, ok := pairs[k]; ok {
			lines[i] = k + "=" + value
			delete(pairs, k)
		}
	}
	if len(pairs) > 0 {
		t.Fatal("missing runtime fields")
	}
	fixtureWrite(t, envPath, strings.Join(lines, "\n"))
	if _, err = f.capture(t); err == nil {
		t.Fatal("ordinary local capture accepted R2")
	}
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	index, err := managedPaths(root, false)
	if err != nil {
		t.Fatal(err)
	}
	check := newPointCheck()
	for i := range index.Files {
		if err := check.scanFile(ctx, root, &index.Files[i], nil); err != nil {
			t.Fatal(err)
		}
	}
	source, err := r2Binding(check, index.Generation)
	if err != nil {
		t.Fatal(err)
	}
	b := InstallerBinding{Assets: installerAssets(check, index), System: m.BackupSystemID, Image: "sha256:" + strings.Repeat("1", 64)}
	for _, body := range []string{fixtureBody + "x", fixtureBody[1:], "X" + fixtureBody[1:]} {
		if bad, e := f.repo.mirror(ctx, source, b, f.engine.rows, strings.NewReader(body)); e == nil {
			bad.cache.Close()
			t.Fatal("accepted changed object")
		}
	}
	mirror, err := f.repo.mirror(ctx, source, b, f.engine.rows, strings.NewReader(fixtureBody))
	if err != nil {
		t.Fatal(err)
	}
	defer mirror.cache.Close()
	if _, err := os.Stat(mirror.cache.Name()); !os.IsNotExist(err) {
		t.Fatal("cache exposed by name")
	}
	mirror.source.Tenant = "wrong"
	if _, e := f.repo.create(ctx, f.req, f.dir, f.template, false, mirror); e == nil {
		t.Fatal("accepted foreign tenant")
	}
	mirror.source = source
	backup, err := f.repo.create(ctx, f.req, f.dir, f.template, false, mirror)
	if err != nil || backup.Assets.Objects != 1 || backup.Assets.Functions != 1 {
		t.Fatalf("R2 capture: %v", err)
	}
	if _, proof, e := f.repo.VerifyInstallerPoint(ctx, backup.BackupID, b.Assets); e != nil || !proof.DatabaseJWTMatched {
		t.Fatal("identity not verified", e)
	}
	if _, _, e := f.repo.VerifyInstallerPoint(ctx, backup.BackupID, strings.Repeat("0", 64)); e == nil {
		t.Fatal("accepted stale assets")
	}
	f.engine.rows[0].Version = "changed"
	if _, _, e := f.repo.VerifyInstallerPoint(ctx, backup.BackupID, b.Assets); e == nil {
		t.Fatal("accepted changed object version")
	}
	f.engine.rows[0] = fixtureRow()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(parent, "isolated")
	if _, _, e := f.repo.VerifyPointIdentity(ctx, backup.BackupID, dest); e != nil {
		t.Fatal(e)
	}
	got, err := os.ReadFile(filepath.Join(dest, storagePrefix, source.Bucket, m.ProjectID, r2Path(fixtureRow())))
	if err != nil || !bytes.Equal(got, []byte(fixtureBody)) {
		t.Fatal("isolated mirror missing", err)
	}
	checkFixtureFunctions(t, dest, nil)
}

func TestInstallerR2Inventory(t *testing.T) {
	row := fixtureRow()
	raw, _ := json.Marshal(row)
	line := "SBI_POINT|" + string(raw) + "\n"
	data := "SBI_SYSTEM|123\n" + line + "SBI_END\n"
	if out, err := r2Inventory(strings.NewReader(data), "123"); err != nil || len(out) != 1 {
		t.Fatal("missing valid inventory", err)
	}
	for _, input := range []string{data + "junk", strings.Replace(data, "123", "456", 1), strings.Replace(data, line, line+line, 1),
		strings.Replace(data, "folder/", "../", 1), strings.Replace(data, pointVersion, "bad", 1), strings.TrimSuffix(data, "SBI_END\n")} {
		if _, err := r2Inventory(strings.NewReader(input), "123"); err == nil {
			t.Fatal("accepted malformed inventory")
		}
	}
}

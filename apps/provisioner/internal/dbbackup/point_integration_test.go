//go:build integration

package dbbackup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

// A real file adapter and physical PG17 backup with explicitly seeded Storage
// catalog rows. This test does not depend on a running Manager or HTTP stack.
func exerciseLocalPoint(t *testing.T, ctx context.Context, r *Repository, req contracts.DatabaseBackupRequest, signingKeys contracts.ProjectSecrets, dir, id, key string, destroy func()) {
	t.Helper()
	seedLegacyPointIdentity(t, ctx, id)
	req.Scope = contracts.BackupScopeLocal
	req.BackupID = "local-sample"
	template := fixtureAssets(t, dir, req)
	fixtureStorageUpload(t, ctx, filepath.Join(dir, storagePrefix))
	sql := func(query string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", "exec", "--user", "postgres", id, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", query)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("seed isolated catalog: %v %.400s", err, out)
		}
	}
	row := fixtureRow()
	sql(fmt.Sprintf(`create schema if not exists storage;
	create table storage.buckets(id text primary key);
	insert into storage.buckets values ('media');
	create table storage.objects(bucket_id text, name text, version text, metadata jsonb);
	insert into storage.objects values ('media','folder/bee.txt','%s',jsonb_build_object('size',%d,'eTag','%s','mimetype','text/plain','cacheControl','max-age=123'));`, pointVersion, *row.Size, row.ETag))
	manual := req
	manual.BackupID = "manual-point"
	env := filepath.Join(dir, ".manager-runtime/current/.env")
	// Both sets of role tokens are internally valid. Only the second set
	// was used by the source database's actual bootstrap SQL.
	_, _, other := renderedFixture(t, req, fixtureSigningKeys(t, false))
	fixtureWrite(t, env, other.Env)
	if _, err := r.Create(ctx, manual, dir, template, false); !errors.Is(err, ErrVerification) {
		t.Fatalf("accepted mismatched credentials: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.root, manual.BackupID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published mismatched point")
	}
	_, _, matching := renderedFixture(t, req, signingKeys)
	fixtureWrite(t, env, matching.Env)
	if saved, err := r.Create(ctx, manual, dir, template, false); err != nil || saved.StorageLockMS != 0 {
		t.Fatalf("manual point: %v", err)
	}
	// Upgrade the legacy project without losing its original database proof.
	exerciseLiveMigration(t, ctx, req, signingKeys, dir, id, true)
	req.CoordinateStorage = true
	exerciseStorageCoordination(t, ctx, r, req, dir, id, template)
	b, err := r.Create(ctx, req, dir, template, false)
	if err != nil {
		t.Fatalf("create coordinated point: %v", err)
	}
	if b.StorageLockMS < 1 || b.StorageLockMS > contracts.MaxStorageLockMS || b.Assets.Objects != 1 || b.Assets.ObjectBytes != *row.Size || b.Assets.Functions != 1 {
		t.Fatalf("unexpected totals: %+v", b.Assets)
	}
	t.Logf("verified %d local files, %d object bytes and %d managed function with a rollback release; storage lock %d ms", b.Assets.Files, b.Assets.ObjectBytes, b.Assets.Functions, b.StorageLockMS)
	r.engine = Docker{}
	sql("update storage.objects set version='wrong-version'")
	bad := req
	bad.BackupID = "mismatch"
	if _, err = r.Create(ctx, bad, dir, template, false); !errors.Is(err, ErrPointCatalog) {
		t.Fatalf("catalog mismatch not rejected: %v", err)
	}
	if _, err = os.Stat(filepath.Join(r.root, bad.BackupID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mismatched point published")
	}
	destroy()
	if changes, err := r.CompareObjects(ctx, manual.BackupID, req.BackupID); err != nil || changes != (ObjectChanges{FromID: manual.BackupID, ToID: req.BackupID, Unchanged: 1}) {
		t.Fatal("offline object comparison", changes, err)
	}
	if err = os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	copyRoot := t.TempDir()
	if err = os.Chmod(copyRoot, 0700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(copyRoot, b.BackupID)
	if err = os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{manifest, artifact, pointArtifact} {
		raw, err := os.ReadFile(filepath.Join(r.root, b.BackupID, name))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(fixtureBody)) || bytes.Contains(raw, []byte(privateValue)) {
			t.Fatal("leaked plaintext in backup")
		}
		if err = os.WriteFile(filepath.Join(dst, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	k, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	copyKey := filepath.Join(t.TempDir(), "offline.key")
	if err = os.WriteFile(copyKey, k, 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "provisioner")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/provisioner").CombinedOutput(); err != nil {
		t.Fatalf("build point CLI: %.300s", out)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "recovered")
	restore := func(dest string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, bin, "verify-backup", "--id", req.BackupID, "--drill", "--check-identity", "--extract-assets", dest)
		cmd.Dir = parent
		cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "DATABASE_BACKUP_ROOT=" + copyRoot, "DATABASE_BACKUP_KEY_FILE=" + copyKey}
		return cmd.Output()
	}
	out, err := restore(target)
	var report struct {
		Verified, Drill, AssetsExtracted bool
		Identity                         IdentityEvidence
		Backup                           contracts.DatabaseBackup
	}
	if err != nil || json.Unmarshal(out, &report) != nil || !report.Verified || !report.Drill || !report.AssetsExtracted || report.Backup != b || strings.Contains(string(out), "bee.txt") || bytes.Contains(out, []byte(privateValue)) {
		t.Fatalf("offline CLI round trip failed: %v", err)
	}
	wantAsymmetric := "absent"
	if signingKeys.JWTKeys != "" {
		wantAsymmetric = "verified"
	}
	if !report.Identity.LegacyRolesVerified || !report.Identity.DatabaseJWTMatched || report.Identity.AsymmetricBundle != wantAsymmetric ||
		bytes.Contains(out, []byte(signingKeys.JWTSecret)) || bytes.Contains(out, []byte(signingKeys.AnonKey)) || bytes.Contains(out, []byte(signingKeys.ServiceRoleKey)) ||
		(signingKeys.ServiceRoleKeyAsymmetric != "" && bytes.Contains(out, []byte(signingKeys.ServiceRoleKeyAsymmetric))) {
		t.Fatal("invalid or sensitive identity evidence")
	}
	t.Logf("offline JWT matched the restored database, legacy roles verified, asymmetric bundle %s; mismatched key rejected without publishing files", wantAsymmetric)
	if _, err = restore(target); err == nil {
		t.Fatal("overwrote an existing directory")
	}
	fixtureStorageRead(t, ctx, filepath.Join(target, storagePrefix))
	checkFixtureFunctions(t, target, func(want string) {
		checkFixtureRuntime(t, ctx, filepath.Join(target, functionPrefix, "demo"), want)
	})
	if err = os.Remove(filepath.Join(dst, pointArtifact)); err != nil {
		t.Fatal(err)
	}
	if _, err = restore(filepath.Join(parent, "missing")); err == nil {
		t.Fatal("missing encrypted asset archive accepted")
	}
	t.Log("offline object read, runtime environment and Edge HTTP before and after rollback passed; wrong catalog version, missing assets and overwrite rejected")
}

// Only run the test's own fixed Deno.serve fixture. Never execute user code
// during backup, verification, or extraction. No project environment is mounted.
func checkFixtureRuntime(t *testing.T, ctx context.Context, dir, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	const script = `
edge-runtime start --ip 127.0.0.1 --port 9000 --main-service /srv/fixture >&2 &
pid=$!
for i in {1..80}; do
  kill -0 "$pid" || exit 1
  if { exec 3<>/dev/tcp/127.0.0.1/9000; } 2>/dev/null; then
    printf 'GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' >&3
    cat <&3
    exit
  fi
  sleep 0.1
done
exit 1`
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network", "none", "--read-only",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--tmpfs", "/tmp:rw,nosuid,nodev,size=67108864",
		"--env", "HOME=/tmp", "--env", "DENO_DIR=/tmp/cache", "--mount", "type=bind,src="+dir+",dst=/srv/fixture,readonly",
		"--entrypoint", "/usr/bin/bash", "supabase/edge-runtime:v1.79.2", "-ec", script)
	var logs bytes.Buffer
	cmd.Stderr = &logs
	out, err := cmd.Output()
	if err != nil || !bytes.HasPrefix(out, []byte("HTTP/1.1 200 ")) || !bytes.HasSuffix(out, []byte("\r\n\r\n"+want)) {
		t.Fatalf("isolated fixture invocation %q: %v %.400s %.500s", want, err, out, logs.String())
	}
}

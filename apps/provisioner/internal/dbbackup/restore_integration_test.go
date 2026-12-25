//go:build integration

package dbbackup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestRestorePointDocker(t *testing.T) {
	backupDockerFixture(t, recoveryExercise(false))
}

func TestModernRestorePointDocker(t *testing.T) {
	databaseFixture(t, recoveryExercise(true), true)
}

// Remote repositories preserve the Agent's physical slug even though
// Manager publishes the logical one. Recovery stays offline on the node.
func TestRemoteRestorePointDocker(t *testing.T) {
	slug := contracts.RemoteProjectSlug("remote-a", "example", "shop-"+randomSuffix()[:14])
	databaseFixtureForSlug(t, recoveryExercise(true), true, slug)
}

func recoveryExercise(modern bool) pointExercise {
	return func(t *testing.T, ctx context.Context, r *Repository, req contracts.DatabaseBackupRequest, keys contracts.ProjectSecrets, dir, source, key string, destroy func()) {
		if !modern {
			seedLegacyPointIdentity(t, ctx, source)
		}
		exerciseRecovery(t, ctx, r, req, keys, dir, source, key, destroy, modern)
	}
}

func exerciseRecovery(t *testing.T, ctx context.Context, r *Repository, req contracts.DatabaseBackupRequest, keys contracts.ProjectSecrets, dir, source, key string, destroy func(), modern bool) {
	t.Helper()
	req.Scope = contracts.BackupScopeLocal
	req.BackupID = "dr-copy"
	template := fixtureAssets(t, dir, req)
	_, _, matching := renderedFixture(t, req, keys)
	fixtureWrite(t, filepath.Join(dir, ".manager-runtime/current/.env"), matching.Env)
	n := fixtureRow()
	fixtureStorageUpload(t, ctx, filepath.Join(dir, storagePrefix))
	sourceKey, err := output(ctx, "exec", source, "sha256sum", "/etc/postgresql-custom/pgsodium_root.key")
	if err != nil || sourceKey == "" {
		t.Fatal("read fixture key fingerprint")
	}
	if _, err := output(ctx, "exec", "--user", "postgres", source, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", `
	CREATE SCHEMA IF NOT EXISTS storage;
	CREATE TABLE storage.objects(bucket_id text, name text, version text, metadata jsonb);
	INSERT INTO storage.objects VALUES ('media','folder/bee.txt','`+pointVersion+`',jsonb_build_object('size',22,'eTag','`+n.ETag+`','mimetype','text/plain','cacheControl','max-age=123'));
	CREATE TABLE public.sbi_rls(owner_id uuid primary key, amount int);
	INSERT INTO public.sbi_rls VALUES ('11111111-1111-1111-1111-111111111111',11), ('22222222-2222-2222-2222-222222222222',22);
	ALTER TABLE public.sbi_rls ENABLE ROW LEVEL SECURITY;
	GRANT SELECT ON public.sbi_rls TO authenticated;
	CREATE POLICY tenant_only ON public.sbi_rls USING(owner_id=auth.uid());`); err != nil {
		t.Fatal("seed Storage and RLS")
	}
	if modern {
		check := func() {
			got, err := output(ctx, "exec", source, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-c", "SELECT current_setting('app.settings.jwt_secret',true) IS NULL")
			if err != nil || got != "t" {
				t.Fatal("unexpected legacy setting")
			}
		}
		check()
		reject := func() {
			if _, err := r.Create(ctx, req, dir, template, false); !errors.Is(err, ErrVerification) {
				t.Fatalf("invalid point: %v", err)
			}
			if _, err := os.Stat(filepath.Join(r.root, req.BackupID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published invalid point")
			}
		}
		reject() // Valid role tokens alone are insufficient.
		rejectHistoricalPoint(t, ctx, r, req, dir, template)
		exerciseLiveMigration(t, ctx, req, keys, dir, source, false)
		check()
		wrong := fixtureSigningKeys(t, false)
		_, _, other := renderedFixture(t, req, wrong)
		env := filepath.Join(dir, ".manager-runtime/current/.env")
		fixtureWrite(t, env, other.Env)
		reject()
		fixtureWrite(t, env, matching.Env)
	}
	b, err := r.Create(ctx, req, dir, template, false)
	if err != nil {
		t.Fatal(err)
	}
	destroy()
	if err = os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	secret, err := os.ReadFile(key)
	keyCopy := filepath.Join(t.TempDir(), "offline.key")
	if err != nil || os.WriteFile(keyCopy, secret, 0600) != nil {
		t.Fatal("offline key")
	}
	bin := filepath.Join(t.TempDir(), "provisioner")
	if exec.CommandContext(ctx, "go", "build", "-o", bin, "../../cmd/provisioner").Run() != nil {
		t.Fatal("build offline CLI")
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "isolated")
	copyRoot := filepath.Join(parent, "offline-copy")
	export := exec.CommandContext(ctx, bin, "export-backup", "--id", b.BackupID, "--target", copyRoot)
	export.Dir = parent
	export.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "DATABASE_BACKUP_KEY_FILE=" + key, "DATABASE_BACKUP_ROOT=" + r.root}
	data, err := export.Output()
	var evidence ExportEvidence
	if err != nil || json.Unmarshal(data, &evidence) != nil || evidence.Backup != b || evidence.VerifiedAt.IsZero() || evidence.Segments != 0 {
		t.Fatal("offline export verification")
	}
	if err := os.Rename(filepath.Join(r.root, b.BackupID), filepath.Join(r.root, "hidden")); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) (RecoveryStatus, error) {
		var s RecoveryStatus
		cmd := exec.CommandContext(ctx, bin, append(args, "--target", target)...)
		cmd.Dir = parent
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "DATABASE_BACKUP_KEY_FILE=" + keyCopy}
		if args[0] == "restore-point" {
			cmd.Env = append(cmd.Env, "DATABASE_BACKUP_ROOT="+copyRoot)
		}
		raw, e := cmd.CombinedOutput()
		if e != nil {
			return s, errors.New(string(raw))
		}
		if strings.Contains(string(raw), privateValue) || strings.Contains(string(raw), keys.JWTSecret) {
			t.Fatal("secret in public evidence")
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			return s, err
		}
		return s, nil
	}
	begin := time.Now()
	s, err := call("restore-point", "--id", b.BackupID)
	if err != nil {
		t.Fatalf("restore-point: %.240s", err)
	}
	if !s.valid(target) || s.Backup != b || s.State != "stopped" || s.Container != s.name() || !s.volumeOK(ctx) {
		t.Fatal("invalid recovery receipt")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		s.abandon(cleanup)
		if s.volumeOK(cleanup) {
			t.Error("failed to remove test recovery volume")
		}
	}()
	t.Logf("isolated verified restore %d ms, source removed, %d objects", time.Since(begin).Milliseconds(), b.Assets.Objects)
	if _, err = call("restore-point", "--id", b.BackupID); err == nil {
		t.Fatal("overwrote a target")
	}
	if err = os.Rename(filepath.Join(copyRoot, b.BackupID), filepath.Join(copyRoot, "removed")); err != nil {
		t.Fatal(err)
	}
	run := func(action, state string) {
		t.Helper()
		got, e := call("recovery-db", "--action", action)
		if e != nil || got.State != state || got.Recovery != s.Recovery {
			t.Fatalf("recovery-db %s state %q: %v", action, got.State, e)
		}
	}
	run("verify", "stopped")
	run("start", "running")
	if _, err := call("recovery-db", "--action", "verify"); err == nil {
		t.Fatal("offline verify accepted running database")
	}
	run("start", "running")
	run("status", "running")
	key2, err := output(ctx, "exec", s.Container, "sha256sum", "/etc/postgresql-custom/pgsodium_root.key")
	if err != nil || key2 != sourceKey {
		t.Fatal("db-config changed")
	}
	sql := func(text, want string) {
		t.Helper()
		got, e := output(ctx, "exec", "--user", "postgres", s.Container, "psql", "-XAtqw", "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", text)
		if e != nil || got != want {
			t.Fatalf("restored SQL check failed: %v", e)
		}
	}
	sql(`BEGIN; SET LOCAL ROLE authenticated; SET LOCAL "request.jwt.claim.sub"='11111111-1111-1111-1111-111111111111'; SELECT amount FROM public.sbi_rls; ROLLBACK;`, "11")
	sql(`SELECT n FROM public.sbi_before_backup; INSERT INTO public.sbi_before_backup VALUES (42);`, "1437")
	run("stop", "stopped")
	run("stop", "stopped")
	run("verify", "stopped")
	tamper := func(script string) {
		args := append(s.runArgs(s.name()+"-prepare"), "--user", "postgres", s.Backup.ImageID, "-ec", "cd /sbi-recovery; "+script)
		if _, e := output(ctx, args...); e != nil {
			t.Fatal("edit fixture", e)
		}
	}
	tamper("echo changed > config/extra.conf")
	for _, action := range []string{"verify", "start"} {
		if _, e := call("recovery-db", "--action", action); e == nil {
			t.Fatal("accepted config drift", action)
		}
	}
	tamper("mv config/extra.conf .removed-conf")
	for _, signal := range []string{"standby.signal", "recovery.signal"} {
		tamper("touch data/" + signal)
		for _, action := range []string{"verify", "start"} {
			if _, e := call("recovery-db", "--action", action); e == nil {
				t.Fatal("accepted incompatible database role", signal, action)
			}
		}
		tamper("mv data/" + signal + " .rejected-" + signal)
	}

	run("verify", "stopped")
	run("start", "running")
	sql(`SELECT sum(n) FROM public.sbi_before_backup;`, "1479")
	if _, err := output(ctx, "exec", "--user", "postgres", s.Container, "/bin/sh", "-ec",
		`cd /sbi-recovery; cp config/pgsodium_root.key .saved-key; echo changed > config/pgsodium_root.key`); err != nil {
		t.Fatal("prepare changed key")
	}
	run("stop", "stopped")
	if _, err := call("recovery-db", "--action", "start"); err == nil {
		t.Fatal("started with a different root key")
	}
	if !s.volumeOK(ctx) {
		t.Fatal("rejected start deleted data")
	}
	repair := append(s.runArgs(s.name()+"-prepare"), "--user", "postgres", s.Backup.ImageID, "-ec",
		`cd /sbi-recovery; mv .saved-key config/pgsodium_root.key`)
	if _, err := output(ctx, repair...); err != nil {
		t.Fatal("restore fixture key")
	}
	run("start", "running")
	sql(`SELECT sum(n) FROM public.sbi_before_backup;`, "1479")
	run("stop", "stopped")
	fixtureStorageRead(t, ctx, filepath.Join(target, "project", storagePrefix))
	checkFixtureFunctions(t, filepath.Join(target, "project"), func(want string) {
		checkFixtureRuntime(t, ctx, filepath.Join(target, "project", functionPrefix, "demo"), want)
	})
	t.Log("persistent offline restart, RLS, original db-config, same-slug isolation, read/write, Storage and versioned Functions passed")
}

// Reproduce the previous publication protocol. The manifest, encryption and
// catalog are valid, but the database contains no independent JWT evidence.
func rejectHistoricalPoint(t *testing.T, ctx context.Context, r *Repository, req contracts.DatabaseBackupRequest, dir, template string) {
	t.Helper()
	req.BackupID = "pre-enrollment"
	stage := filepath.Join(r.root, req.BackupID)
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	b := contracts.DatabaseBackup{DatabaseBackupRequest: req, Format: contracts.DatabaseBackupFormat, TemplateSHA256: template}
	before, err := scanPoint(ctx, dir, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.captureBase(ctx, stage, dir, &b); err != nil {
		t.Fatal(err)
	}
	if err = r.sealPoint(ctx, stage, dir, &b, before); err != nil {
		t.Fatal(err)
	}
	b.Assets, err = r.verifyPoint(ctx, stage, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeManifest(stage, r.keys, b); err != nil {
		t.Fatal(err)
	}
	if _, err = r.load(stage, req.BackupID); err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "unproven")
	if _, err = r.RestorePoint(ctx, req.BackupID, target); !errors.Is(err, ErrVerification) {
		t.Fatalf("historical point missing evidence: %v", err)
	}
	if _, err = os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published unverified assets")
	}
	t.Log("rejected authenticated historical point without database proof before publication")
}

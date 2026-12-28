//go:build integration

package dbbackup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
)

// Explicit opt-in. The ephemeral source has no ports, no external network,
// a private temporary PGDATA and a uniquely named test configuration volume.
func TestDatabaseBackupDocker(t *testing.T) {
	backupDockerFixture(t, nil)
}

func TestLocalPointDocker(t *testing.T) {
	backupDockerFixture(t, exerciseLocalPoint)
}

type pointExercise func(*testing.T, context.Context, *Repository, contracts.DatabaseBackupRequest, contracts.ProjectSecrets, string, string, string, func())

func backupDockerFixture(t *testing.T, exercise pointExercise) {
	databaseFixture(t, exercise, false)
}

func databaseFixture(t *testing.T, exercise pointExercise, modern bool) {
	databaseFixtureForSlug(t, exercise, modern, "sbi-test-"+randomSuffix()[:14])
}

func databaseFixtureForSlug(t *testing.T, exercise pointExercise, modern bool, slug string) {
	image := os.Getenv("SBI_TEST_BACKUP_IMAGE")
	if image == "" {
		t.Skip("set SBI_TEST_BACKUP_IMAGE to a cached Supabase PostgreSQL 17 test image")
	}
	if image != "supabase/postgres:17.6.1.136" && image != "public.ecr.aws/supabase/postgres:17.6.1.156" {
		t.Fatal("unsupported fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	project := "supabase-manager-" + slug
	vol := project + "_db-config"
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, slug)
	data := filepath.Join(dir, "volumes/db/data")
	snapshot, err := officialtemplate.SelectedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(data), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"_supabase.sql", "webhooks.sql", "jwt.sql", "logs.sql", "pooler.sql", "realtime.sql", "roles.sql", "privileges.sql"} {
		content := snapshot.Files["volumes/db/"+name]
		if len(content) == 0 {
			t.Fatalf("missing bootstrap SQL %s", name)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(data), name), content, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture %s: %v: %.400s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if run("volume", "ls", "-q", "--filter", "name=^"+vol+"$") != "" {
		t.Fatal("fixture volume already exists")
	}
	fixture := `services:
  db:
    image: ` + image + `
    network_mode: none
    pull_policy: never
    environment:
      POSTGRES_PASSWORD: isolated-fixture-12345678
      POSTGRES_DB: postgres
      POSTGRES_HOST: /var/run/postgresql
      PGPORT: "5432"
      JWT_SECRET: fixture-only-never-used-to-sign-anything
      JWT_EXP: "3600"
    command: ["postgres","-c","config_file=/etc/postgresql/postgresql.conf","-c","listen_addresses=localhost","-c","checkpoint_completion_target=0","-c","log_min_messages=fatal"]
    healthcheck:
      test: ["CMD","pg_isready","-U","postgres","-h","localhost"]
      interval: 1s
      timeout: 5s
      retries: 30
    volumes:
      - ./volumes/db/roles.sql:/docker-entrypoint-initdb.d/init-scripts/99-roles.sql:ro
      - ./volumes/db/privileges.sql:/docker-entrypoint-initdb.d/migrations/99-privileges.sql:ro
      - ./volumes/db/realtime.sql:/docker-entrypoint-initdb.d/migrations/99-realtime.sql:ro
      - ./volumes/db/webhooks.sql:/docker-entrypoint-initdb.d/init-scripts/98-webhooks.sql:ro
      - ./volumes/db/jwt.sql:/docker-entrypoint-initdb.d/init-scripts/99-jwt.sql:ro
      - ./volumes/db/_supabase.sql:/docker-entrypoint-initdb.d/migrations/97-_supabase.sql:ro
      - ./volumes/db/logs.sql:/docker-entrypoint-initdb.d/migrations/99-logs.sql:ro
      - ./volumes/db/pooler.sql:/docker-entrypoint-initdb.d/migrations/99-pooler.sql:ro
      - ./volumes/db/data:/var/lib/postgresql/data
      - db-config:/etc/postgresql-custom
volumes:
  db-config: {}
`
	var signingKeys contracts.ProjectSecrets
	if exercise != nil {
		signingKeys = fixtureSigningKeys(t, image == "supabase/postgres:17.6.1.136")
		signingKeys.DatabasePassword = "isolated-fixture-12345678"
		if modern {
			fixture = strings.Replace(fixture, "      JWT_SECRET: fixture-only-never-used-to-sign-anything\n", "", 1)
		}
		fixture = strings.Replace(fixture, "fixture-only-never-used-to-sign-anything", signingKeys.JWTSecret, 1)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	runner := compose.NewRunner(compose.OSExecutor{})
	ref := compose.ProjectRef{Slug: slug, Dir: dir}
	release, err := runner.ReserveDatabaseConfig(ctx, ref, "example")
	if err != nil {
		t.Fatal(err)
	}
	removed := false
	t.Cleanup(func() {
		if removed {
			return
		}
		clean, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := runner.DownRuntime(clean, ref); err != nil {
			t.Errorf("clean up fixture: %v", err)
		}
		if err := release(clean); err != nil {
			t.Errorf("release owned volume %s: %v", vol, err)
		}
	})
	if _, err = runner.ReserveDatabaseConfig(ctx, ref, "example"); err == nil {
		t.Fatal("adopted a previously reserved volume")
	}
	if err = runner.UpDatabase(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err = runner.VerifyDatabaseBootstrap(ctx, ref); err != nil {
		t.Fatal(err)
	}
	id := run("ps", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service=db")
	if !dockerID.MatchString(id) {
		t.Fatal("expected unique fixture container")
	}
	stopped := false
	stop := func() {
		if !stopped {
			if err := exec.Command("docker", "stop", "-t", "10", id).Run(); err != nil {
				t.Errorf("stop test source %s: %v", id, err)
			}
			stopped = true
		}
	}
	t.Cleanup(stop)
	for i := 0; i < 150; i++ {
		logs := run("logs", id)
		if strings.Contains(logs, "init process complete") {
			break
		}
		if i == 149 {
			t.Fatal("source init timed out")
		}
		time.Sleep(300 * time.Millisecond)
	}
	run("exec", id, "/bin/sh", "-ec", `for i in $(seq 1 20); do pg_isready -q -U supabase_admin && exit 0; sleep .5; done; exit 1`)
	run("exec", id, "psql", "-U", "supabase_admin", "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1", "-c", "create table public.sbi_before_backup(n int); insert into public.sbi_before_backup values(1437)")
	if _, _, err = sourceContainer(ctx, dir, slug); err != nil {
		t.Fatalf("invalid fixture mount: %s", run("inspect", "--format", "{{json .Mounts}}", id))
	}
	req := contracts.DatabaseBackupRequest{BackupID: "sample", ProjectID: "example", Slug: slug, Revision: 1}
	meta, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "project.json"), meta, 0600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "key")
	var material [32]byte
	rand.Read(material[:])
	if err := os.WriteFile(key, []byte(hex.EncodeToString(material[:])+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	repo, err := Open(root, key, Docker{})
	if err != nil {
		t.Fatal(err)
	}
	template := strings.Repeat("2", 64)
	if _, err = repo.Create(ctx, req, dir, template, false); !errors.Is(err, ErrReplication) {
		t.Fatalf("default authentication should refuse backup: %v", err)
	}
	if Prepare(ctx, filepath.Join(parent, "wrong"), slug) == nil {
		t.Fatal("prepared a different project root")
	}
	for range 2 {
		if err := Prepare(ctx, parent, slug); err != nil {
			t.Fatalf("prepare local replication: %v", err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if exercise != nil {
		exercise(t, ctx, repo, req, signingKeys, dir, id, key, func() {
			stop()
			if err := runner.DownRuntime(ctx, ref); err != nil {
				t.Fatal(err)
			}
			if err := runner.DeleteDatabaseConfig(ctx, ref, req.ProjectID); err != nil {
				t.Fatal(err)
			}
			removed = true
		})
		return
	}
	b, err := repo.Create(ctx, req, dir, template, false)
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	t.Logf("sealed %d bytes, PostgreSQL %d timeline %d WAL %s..%s", b.Bytes, b.PostgresVersion, b.Timeline, b.StartLSN, b.EndLSN)
	binary := filepath.Join(t.TempDir(), "provisioner")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", binary, "../../cmd/provisioner").CombinedOutput(); err != nil {
		t.Fatalf("build recovery CLI: %.500s", out)
	}
	enable := exec.CommandContext(ctx, binary, "archive-wal", "--id", b.BackupID, "--action", "enable")
	enable.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "DATABASE_BACKUP_ROOT=" + root, "DATABASE_BACKUP_KEY_FILE=" + key, "PROJECT_ROOT=" + parent}
	var response struct{ WAL *contracts.WALArchiveStatus }
	if out, err := enable.Output(); err != nil || json.Unmarshal(out, &response) != nil || response.WAL == nil || response.WAL.BackupID != b.BackupID {
		t.Fatalf("activate WAL via CLI: %v", err)
	}
	status, err := repo.WALStatus(b.ProjectID)
	if err != nil || status == nil || status.State != response.WAL.State {
		t.Fatalf("activate WAL: %v", err)
	}
	sql := func(statement string) string {
		return run("exec", "--user", "postgres", id, "psql", "-U", "supabase_admin", "-d", "postgres", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-c", statement)
	}
	t.Logf("source max_slot_wal_keep_size %s", sql("show max_slot_wal_keep_size"))
	if status.Retention != nil || sql("select count(*) from pg_replication_slots where slot_name like 'sbi_wal_%'") != "0" {
		t.Fatal("ordinary collection modified source retention")
	}
	protect := exec.CommandContext(ctx, binary, "archive-wal", "--id", b.BackupID, "--action", "protect")
	protect.Env = enable.Env
	if out, err := protect.CombinedOutput(); err != nil || json.Unmarshal(out, &response) != nil || response.WAL == nil || response.WAL.Retention == nil || response.WAL.Retention.State != "reserved" || strings.Contains(string(out), "sbi_wal_") {
		t.Fatalf("protect via CLI: %v %.450s", err, out)
	}
	binding, err := repo.activeWAL(b.ProjectID)
	if err != nil || binding.Slot == nil || binding.Slot.Pending {
		t.Fatal("missing managed slot")
	}
	slotSQL := "select restart_lsn from pg_replication_slots where slot_name='" + binding.Slot.Name + "'"
	initial := sql(slotSQL)
	if initial == "" || response.WAL.Retention.RestartLSN != initial {
		t.Fatal("missing source reservation")
	}
	sql("update public.sbi_before_backup set n=222")
	targetLSN := sql("select pg_current_wal_flush_lsn()")
	target := sql(`select to_char(clock_timestamp() at time zone 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`)
	sql("select pg_switch_wal()")
	// Simulate temporarily losing access to the WAL directory. The
	// acknowledgement on the source must remain at the previous point.
	walPath := repo.walDir(b)
	if err = os.Rename(walPath, walPath+".offline"); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.ArchiveWAL(ctx, parent, b.BackupID, "sync"); err == nil || sql(slotSQL) != initial {
		t.Fatal("advanced during repository outage")
	}
	if err = os.Rename(walPath+".offline", walPath); err != nil {
		t.Fatal(err)
	}
	// A restarted collector must pick up the signed binding.
	restarted, err := Open(root, key, Docker{})
	if err != nil {
		t.Fatal(err)
	}
	restarted.pollWAL(ctx, parent)
	status, err = repo.WALStatus(b.ProjectID)
	if err != nil || status == nil || status.State != "archived" || status.Segments < 1 {
		t.Fatalf("first WAL: %+v %v", status, err)
	}
	if status.Retention == nil || status.Retention.RestartLSN != status.EndLSN || sql(slotSQL) != status.EndLSN {
		t.Fatalf("source did not confirm durable WAL: %+v", status.Retention)
	}
	t.Logf("source held at %s during outage, resumed to %s", initial, status.EndLSN)
	previous := status.Segments
	run("exec", id, "psql", "-U", "supabase_admin", "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1", "-c", "update public.sbi_before_backup set n=999")
	status, err = repo.ArchiveWAL(ctx, parent, b.BackupID, "switch")
	if err != nil || status == nil || status.Segments <= previous {
		t.Fatalf("second WAL: %+v %v", status, err)
	}
	t.Logf("WAL: %d segments covering [%s,%s), target %s", status.Segments, status.StartLSN, status.EndLSN, target)
	if _, err = repo.ArchiveWAL(ctx, parent, b.BackupID, "disable"); err != nil {
		t.Fatal(err)
	}
	if active, err := repo.WALStatus(b.ProjectID); err != nil || active != nil {
		t.Fatal("collector still active")
	}
	if sql(slotSQL) != "" {
		t.Fatal("disable left a managed slot")
	}
	pressure := exerciseWALRetention(t, ctx, repo, req, parent, dir, id, template, sql)
	stop()
	if err := runner.DownRuntime(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := runner.DeleteDatabaseConfig(ctx, ref, "different-project"); err == nil {
		t.Fatal("removed unrelated configuration")
	}
	if err := runner.DeleteDatabaseConfig(ctx, ref, "example"); err != nil {
		t.Fatal(err)
	}
	removed = true
	pressure.checkRecoveredRows(t, ctx, repo)
	// Verify that an explicit delete releases the slug. A preexisting
	// PGDATA is still protected separately by projectfs.
	releaseAgain, err := runner.ReserveDatabaseConfig(ctx, ref, "new-id")
	if err != nil {
		t.Fatal(err)
	}
	if err := releaseAgain(ctx); err != nil {
		t.Fatal(err)
	}
	// Move only the committed archive and key to new private directories.
	// The offline CLI must work without Manager or a project workspace.
	copyRoot := t.TempDir()
	if err := os.Chmod(copyRoot, 0700); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(copyRoot, b.BackupID)
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dest, "wal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dest, "wal"), os.DirFS(repo.walDir(b))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{manifest, artifact} {
		data, err := os.ReadFile(filepath.Join(root, b.BackupID, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	copyKey := filepath.Join(t.TempDir(), "recovery.key")
	if err := os.WriteFile(copyKey, []byte(hex.EncodeToString(material[:])), 0600); err != nil {
		t.Fatal(err)
	}
	verify := exec.CommandContext(ctx, binary, "verify-backup", "--id", b.BackupID, "--drill")
	verify.Dir = copyRoot
	verify.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "DATABASE_BACKUP_ROOT=" + copyRoot, "DATABASE_BACKUP_KEY_FILE=" + copyKey}
	out, err := verify.Output()
	var result struct {
		Verified, Drill bool
		Backup          contracts.DatabaseBackup
		ElapsedMS       int64
	}
	if err != nil || json.Unmarshal(out, &result) != nil || !result.Verified || !result.Drill || result.Backup != b {
		t.Fatalf("offline verification CLI failed: %v", err)
	}
	t.Logf("disconnected recovery CLI verified disposable database in %d ms", result.ElapsedMS)
	other, err := Open(copyRoot, copyKey, Docker{})
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(filepath.Join(dest, artifact))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	assertMarker := func(src io.Reader, want string, actions ...string) error {
		script := "set -x\n" + strings.Replace(verifyScript, " start\ntrap", " start || { tail -n 6 \"$work/startup.log\"; exit 1; }\ntrap", 1) + `
test "$(psql -XAtqw -h "$work" -U supabase_admin -d postgres -c 'select n from public.sbi_before_backup')" = ` + want
		args := []string{"run", "--rm", "-i", "--pull=never", "--network", "none", "--user", "postgres", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--entrypoint", "/bin/sh", b.ImageID, "-ec", script, "verify", b.SystemID}
		cmd := exec.CommandContext(ctx, "docker", append(args, actions...)...)
		cmd.Stdin = src
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("fixture restore failed: %s", out[max(0, len(out)-2400):])
		}
		return err
	}
	err = other.keys.withArchive(file, b, func(src io.Reader) error { return assertMarker(src, "1437", "drill") })
	if err != nil {
		t.Fatal(err)
	}
	chain, err := other.readChain(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, point := range []RecoveryTarget{{Time: target}, {LSN: targetLSN}} {
		args, err := point.arguments(chain)
		if err != nil {
			t.Fatal(err)
		}
		err = other.recoveryInput(ctx, b, chain, func(src io.Reader) error { return assertMarker(src, "222", args...) })
		if err != nil {
			t.Fatalf("PITR %s did not restore intermediate marker: %v", args[1], err)
		}
		t.Logf("PITR %s restored 222 (base 1437, latest 999)", args[1])
	}
	offline := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, append([]string{"verify-backup", "--id", b.BackupID}, args...)...)
		cmd.Env, cmd.Dir = verify.Env, verify.Dir
		return cmd.Output()
	}
	out, err = offline("--drill", "--target-time", target)
	var report struct {
		Verified, Drill bool
		Target          RecoveryTarget
		Replay          *ReplayEvidence
		Segments        uint64
		ElapsedMs       int64
	}
	if err != nil || json.Unmarshal(out, &report) != nil || !report.Verified || !report.Drill || report.Target.Time != target || report.Segments != status.Segments {
		t.Fatalf("CLI PITR: %v", err)
	}
	targetAt, _ := time.Parse(time.RFC3339Nano, target)
	if report.Replay == nil || report.Replay.ReplayLSN == "" || report.Replay.LastTransactionAt == nil || report.Replay.LastTransactionAt.After(targetAt) || report.Replay.RecoveryTimeline <= b.Timeline {
		t.Fatalf("invalid replay evidence: %+v", report.Replay)
	}
	t.Logf("disconnected PITR CLI completed in %d ms, replay %s, timeline %d, last transaction %s", report.ElapsedMs, report.Replay.ReplayLSN, report.Replay.RecoveryTimeline, report.Replay.LastTransactionAt.Format(time.RFC3339Nano))
	out, err = offline("--drill", "--target-lsn", targetLSN)
	var lsnResult WALVerification
	if err != nil || json.Unmarshal(out, &lsnResult) != nil || lsnResult.Target == nil || lsnResult.Target.LSN != targetLSN || lsnResult.Replay == nil || lsnResult.Replay.RecoveryTimeline <= b.Timeline {
		t.Fatalf("CLI LSN recovery: %v", err)
	}
	t.Logf("disconnected LSN CLI target %s, replay %s, timeline %d", targetLSN, lsnResult.Replay.ReplayLSN, lsnResult.Replay.RecoveryTimeline)
	if _, err = offline("--drill", "--target-time", "2099-01-01T00:00:00Z"); err == nil {
		t.Fatal("accepted unreachable target")
	}
	if _, err = offline("--wal"); err != nil {
		t.Fatal("offline WAL verification failed")
	}
	if err = os.Remove(filepath.Join(dest, "wal", newChain(b).name(b)+".enc")); err != nil {
		t.Fatal(err)
	}
	if _, err = offline("--wal"); err == nil {
		t.Fatal("accepted missing WAL segment")
	}
}

// Only legacy recovery points have this database-side identity evidence.
// Current official init SQL intentionally omits it. Keep the production
// verifier strict and model a pre-upgrade source only in these two drills.
func seedLegacyPointIdentity(t *testing.T, ctx context.Context, id string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", "--user", "postgres", id, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-f", "-")
	cmd.Stdin = strings.NewReader(`\getenv fixture_secret JWT_SECRET
ALTER DATABASE postgres SET "app.settings.jwt_secret" TO :'fixture_secret';
`)
	if err := cmd.Run(); err != nil {
		t.Fatalf("prepare isolated legacy point identity: %v", err)
	}
}

func exerciseLiveMigration(t *testing.T, ctx context.Context, req contracts.DatabaseBackupRequest, keys contracts.ProjectSecrets, dir, id string, legacy bool) {
	t.Helper()
	root, err := projectfs.New(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	runner := compose.NewRunner(compose.OSExecutor{})
	migrate := func(s contracts.ProjectSecrets) error {
		return MigrateLiveIdentity(ctx, root, runner, contracts.NewBackupIdentityMigration(req.ProjectID, req.Slug, req.Revision, s))
	}
	state := func() string {
		result, err := output(ctx, "exec", id, "psql", "-XAtqw", "-U", "supabase_admin", "-d", "postgres", "-c", "SELECT coalesce(current_setting('sbi.jwt_binding_v1',true),'missing')")
		if err != nil {
			t.Fatal("inspect binding")
		}
		return result
	}
	wrong := fixtureSigningKeys(t, false)
	wrong.DatabasePassword = keys.DatabasePassword
	_, _, other := renderedFixture(t, req, wrong)
	env := filepath.Join(dir, ".manager-runtime/current/.env")
	original, err := os.ReadFile(env)
	if err != nil {
		t.Fatal(err)
	}
	if migrate(wrong) == nil || state() != "missing" {
		t.Fatal("registered mismatched Manager credentials")
	}
	if legacy {
		fixtureWrite(t, env, other.Env)
		if migrate(wrong) == nil || state() != "missing" {
			t.Fatal("ignored legacy database conflict")
		}
		fixtureWrite(t, env, string(original))
	}
	if err := migrate(keys); err != nil {
		t.Fatalf("automatic migration: %v", err)
	}
	meta, err := root.Metadata(req.Slug)
	if err != nil || meta.Revision != req.Revision || meta.BackupSystemID == "" {
		t.Fatal("missing enrollment metadata")
	}
	marker := state()
	if len(marker) != 64 {
		t.Fatal("missing persisted binding")
	}
	before, err := os.Stat(filepath.Join(dir, "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = migrate(keys); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(filepath.Join(dir, "project.json"))
	if err != nil || !os.SameFile(before, after) || state() != marker {
		t.Fatal("repeated enrollment changed metadata or binding")
	}
	fixtureWrite(t, env, other.Env)
	if migrate(wrong) == nil || state() != marker {
		t.Fatal("overwrote conflicting binding")
	}
	fixtureWrite(t, env, string(original))
	t.Log("automatic migration, conflict rejection and read-only repeat passed")
}

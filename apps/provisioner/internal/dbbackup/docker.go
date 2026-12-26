package dbbackup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

type Docker struct{}

var dockerID = regexp.MustCompile("^[a-f0-9]{64}$")

// Never return docker stderr, SQL output or a rendered environment to the API.
func output(ctx context.Context, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "docker", args...)
	var buf limitedBuffer
	c.Stdout = &buf
	if err := c.Run(); err != nil {
		return "", ErrSource
	}
	return strings.TrimSpace(buf.data.String()), nil
}

type limitedBuffer struct{ data bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.data.Len()+len(p) > 65536 {
		return 0, ErrSource
	}
	return b.data.Write(p)
}

func sourceContainer(ctx context.Context, dir, slug string) (string, string, error) {
	id, image, err := liveDatabaseContainer(ctx, dir, slug)
	if err != nil {
		return "", "", ErrSource
	}
	return id, image, nil
}

// Only an unavailable daemon or absent running container is retryable.
// Ambiguous labels or unexpected mounts are ownership conflicts.
func liveDatabaseContainer(ctx context.Context, dir, slug string) (string, string, error) {
	return databaseContainer(ctx, dir, slug, false)
}

func databaseContainer(ctx context.Context, dir, slug string, cold bool) (string, string, error) {
	project := "supabase-manager-" + slug
	args := []string{"ps", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project=" + project, "--filter", "label=com.docker.compose.service=db"}
	if cold {
		args = append(args, "--all")
	}
	id, err := output(ctx, args...)
	if err != nil || id == "" {
		return "", "", ErrSource
	}
	if !dockerID.MatchString(id) {
		return "", "", ErrVerification
	}
	if cold {
		const state = `{{.State.Status}}|{{.State.Pid}}|{{.State.Running}}|{{.State.OOMKilled}}|{{.State.ExitCode}}|{{.State.Error}}`
		v, err := output(ctx, "inspect", "--format", state, id)
		if err != nil || v != "exited|0|false|false|0|" {
			return "", "", ErrVerification
		}
	}
	const format = `{{.Image}}
{{index .Config.Labels "com.docker.compose.project.working_dir"}}
{{json .Mounts}}`
	text, err := output(ctx, "container", "inspect", "--format", format, id)
	fields := strings.Split(text, "\n")
	if err != nil || len(fields) != 3 || fields[1] != dir || !strings.HasPrefix(fields[0], "sha256:") || !dockerID.MatchString(fields[0][7:]) {
		return "", "", ErrVerification
	}
	var mounts []struct{ Type, Source, Destination, Name string }
	if json.Unmarshal([]byte(fields[2]), &mounts) != nil {
		return "", "", ErrVerification
	}
	data, config := false, false
	for _, m := range mounts {
		switch m.Destination {
		case "/var/lib/postgresql/data":
			expected := filepath.Join(dir, "volumes/db/data")
			data = m.Type == "bind" && m.Source == expected
			// Docker Desktop can report the VM mount path. Never strip a
			// prefix on a native server where it is a different directory.
			if m.Type == "bind" && m.Source == "/host_mnt"+expected {
				platform, err := output(ctx, "info", "--format", "{{.OperatingSystem}}")
				data = err == nil && platform == "Docker Desktop"
			}
		case "/etc/postgresql-custom":
			config = m.Type == "volume" && m.Name == project+"_db-config"
		}
	}
	if !data || !config {
		return "", "", ErrVerification
	}
	return id, fields[0], nil
}

// Stream directly from the pinned running container, never through CombinedOutput.
func fromContainer(ctx context.Context, id string, command []string, copyArchive func(io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := append([]string{"exec", "--user", "postgres", id}, command...)
	c := exec.CommandContext(ctx, "docker", args...)
	pipe, err := c.StdoutPipe()
	if err != nil || c.Start() != nil {
		return ErrSource
	}
	err = copyArchive(pipe)
	if err == nil {
		_, err = io.Copy(io.Discard, pipe)
	}
	if err != nil {
		cancel()
	}
	result := c.Wait()
	if err != nil {
		return err
	}
	if result != nil {
		return ErrSource
	}
	return nil
}

func (Docker) Capture(ctx context.Context, dir string, b *contracts.DatabaseBackup, dst io.Writer) error {
	id, image, err := sourceContainer(ctx, dir, b.Slug)
	if err != nil {
		return err
	}
	const query = `SELECT current_setting('server_version_num'),system_identifier FROM pg_control_system()
 WHERE NOT pg_is_in_recovery() AND current_setting('data_directory')='/var/lib/postgresql/data'
 AND NOT EXISTS (SELECT 1 FROM pg_tablespace WHERE spcname NOT IN ('pg_default','pg_global'))`
	result, err := output(ctx, "exec", "--user", "postgres", id, "psql", "-XAtw", "-U", "supabase_admin", "-d", "postgres", "-c", query)
	version, system, ok := strings.Cut(result, "|")
	v, _ := strconv.Atoi(version)
	if err != nil || !ok || v/10000 != 17 {
		return ErrSource
	}
	b.ImageID, b.PostgresVersion, b.SystemID = image, v, system
	tw := tar.NewWriter(dst)
	defer tw.Close()
	// The pgsodium key is stored outside PGDATA. No external link is followed.
	err = fromContainer(ctx, id, []string{"tar", "-C", "/etc/postgresql-custom", "-cf", "-", "."}, func(src io.Reader) error {
		return copyTree(src, tw, "config", b)
	})
	if err != nil {
		return err
	}
	// With fetch, PG17 emits base files, the required WAL and the backup
	// manifest to one tar stream. Missing recycled segments fail the backup.
	err = fromContainer(ctx, id, []string{"pg_basebackup", "-w", "-h", "/var/run/postgresql", "-U", "postgres", "-Ft", "-D", "-", "-X", "fetch", "--manifest-checksums=SHA256"}, func(src io.Reader) error {
		return copyTree(src, tw, "data", b)
	})
	if errors.Is(err, ErrSource) {
		return ErrReplication
	}
	if err != nil {
		return err
	}
	if current, img, err := sourceContainer(ctx, dir, b.Slug); err != nil || current != id || img != image {
		return ErrSource
	}
	return tw.Close()
}

// PostgreSQL streams a potentially large Files array before the WAL ranges.
// Keep only the tail. Multi-timeline bases are deliberately unsupported.
type manifestTail []byte

func (t *manifestTail) Write(p []byte) (int, error) {
	n := len(p)
	const keep = 4096
	if n >= keep {
		*t = append((*t)[:0], p[n-keep:]...)
	} else {
		if len(*t)+n > keep {
			*t = append((*t)[:0], (*t)[len(*t)+n-keep:]...)
		}
		*t = append(*t, p...)
	}
	return n, nil
}
func (t manifestTail) ranges(b *contracts.DatabaseBackup) error {
	off := bytes.LastIndex(t, []byte(`"WAL-Ranges"`))
	if off < 0 {
		return errInvalid
	}
	var w struct {
		Ranges []struct {
			Timeline uint32
			Start    string `json:"Start-LSN"`
			End      string `json:"End-LSN"`
		} `json:"WAL-Ranges"`
	}
	if json.Unmarshal(append([]byte{'{'}, t[off:]...), &w) != nil || len(w.Ranges) != 1 {
		return errInvalid
	}
	b.Timeline, b.StartLSN, b.EndLSN = w.Ranges[0].Timeline, w.Ranges[0].Start, w.Ranges[0].End
	return nil
}

func copyTree(src io.Reader, dst *tar.Writer, prefix string, b *contracts.DatabaseBackup) error {
	tr := tar.NewReader(src)
	var tail manifestTail
	var rootKey bool
	for {
		entry, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errInvalid
		}
		name := strings.TrimSuffix(strings.TrimPrefix(entry.Name, "./"), "/")
		if (name == "" || name == ".") && entry.Typeflag == tar.TypeDir {
			continue
		}
		if !filepath.IsLocal(name) || name != path.Clean(name) || strings.ContainsAny(name, "\\\n\r") || entry.Typeflag != tar.TypeDir && entry.Typeflag != tar.TypeReg {
			return errInvalid
		}
		if name == "standby.signal" || name == "recovery.signal" || name == "postmaster.pid" {
			return errInvalid
		}
		h := &tar.Header{Name: prefix + "/" + name, Typeflag: entry.Typeflag, Size: entry.Size, Mode: entry.Mode & 0700, ModTime: entry.ModTime}
		if err = dst.WriteHeader(h); err != nil {
			return err
		}
		var to io.Writer = dst
		if prefix == "data" && name == "backup_manifest" {
			to = io.MultiWriter(dst, &tail)
		}
		if prefix == "config" && name == "pgsodium_root.key" {
			rootKey = entry.Size == 64 && entry.Typeflag == tar.TypeReg
		}
		if _, err = io.Copy(to, tr); err != nil {
			return err
		}
	}
	if prefix == "config" {
		if !rootKey {
			return errInvalid
		}
		return nil
	}
	if len(tail) == 0 {
		return ErrSource
	}
	return tail.ranges(b)
}

const verifyScript = `set -eu
umask 077
work=$(mktemp -d)
cd "$work"
tar -xf -
if [ "$2" = pitr ]; then
  # The writer appends this final sentinel only after validating the chain.
  test -f wal/complete
fi
chmod 0700 data
test "$(cat data/PG_VERSION)" = 17
test -s config/pgsodium_root.key
test ! -e data/standby.signal && test ! -e data/recovery.signal
actual=$(LC_ALL=C pg_controldata data | awk -F ': *' '/Database system identifier/ {print $2}')
test "$actual" = "$1"
pg_verifybackup data
if [ "$2" = verify ]; then exit 0; fi
` + isolatedBoot + verifyWrite

// Used by both disposable verification and offline materialization. PostgreSQL
// itself must promote after reaching the requested recovery boundary.
const isolatedBoot = `cp -R config/. /etc/postgresql-custom/
# This is the container's disposable filesystem, with no mounts, no
# published ports, no outbound network and no production service processes.
test ! -e data/postmaster.pid
max=$(LC_ALL=C pg_controldata data | awk -F ': *' '/^[Mm]ax_connections setting/ {print $2}')
test -n "$max"
restore="-c restore_command="
if [ "$2" = pitr ]; then
  test -n "$3" && test -n "$4" && test -n "$5" || exit 1
  restore=""
  cat >> data/postgresql.auto.conf <<EOF

restore_command = 'cp "$work/wal/%f" "%p"'
recovery_target_$3 = '$4'
recovery_target_timeline = '$5'
recovery_target_inclusive = 'on'
recovery_target_action = 'promote'
EOF
  touch data/recovery.signal
fi
pg_ctl -D "$work/data" -l "$work/startup.log" -w -t 120 -o "-c config_file=/etc/postgresql/postgresql.conf -c data_directory=$work/data -c max_connections=$max -c archive_mode=off $restore -c archive_cleanup_command= -c recovery_end_command= -c shared_preload_libraries=pgsodium -c listen_addresses= -c unix_socket_directories=$work -c primary_conninfo= -c hot_standby=off" start
trap 'pg_ctl -D "$work/data" -m fast -w stop' EXIT
for i in $(seq 1 240); do
  if pg_isready -q -h "$work" -p 5432 -U supabase_admin -d postgres; then break; fi
  pg_ctl -D "$work/data" status >/dev/null || exit 1
  sleep .5
done
if [ "$2" = pitr ]; then
  test ! -e data/recovery.signal
  evidence=$(psql -XAtqw -h "$work" -p 5432 -U supabase_admin -d postgres -v ON_ERROR_STOP=1 -c "SELECT pg_last_wal_replay_lsn(), timeline_id, (extract(epoch FROM pg_last_xact_replay_timestamp()) * 1000000)::bigint FROM pg_control_checkpoint() WHERE NOT pg_is_in_recovery() AND pg_last_wal_replay_lsn() IS NOT NULL AND timeline_id > $5")
  test -n "$evidence"
  printf 'SBI_PITR|%s\n' "$evidence"
fi
`

const verifyWrite = `result=$(psql -XAtqw -h "$work" -p 5432 -U supabase_admin -d postgres -v ON_ERROR_STOP=1 -c "SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery(); BEGIN; CREATE TABLE public.sbi_drill_$$ (id int); INSERT INTO public.sbi_drill_$$ VALUES (17); SELECT id FROM public.sbi_drill_$$; ROLLBACK;")
test "$result" = "$(printf '%s\n17' "$1")"
`

func (Docker) Verify(ctx context.Context, b contracts.DatabaseBackup, src io.Reader, drill bool) error {
	if b.Validate(b.DatabaseBackupRequest) != nil {
		return errInvalid
	}
	action := "verify"
	if drill {
		action = "drill"
	}
	return runVerifier(ctx, b, src, nil, nil, action)
}

const objectRowsSQL = `SELECT 'SBI_POINT|' || json_build_object(
    'Bucket',o.bucket_id,'Name',o.name,'Version',o.version,
    'Size',(o.metadata->>'size')::bigint,'ETag',o.metadata->>'eTag',
    'MIME',o.metadata->>'mimetype','Cache',o.metadata->>'cacheControl',
    'Encoding',o.metadata->>'contentEncoding')::text
    FROM storage.objects o`

// Export only object reconciliation fields, from an isolated restored copy.
// No SQL is executed against a live project for this check.
const pointCatalogScript = `
point_sql() {
  psql -XAtqw -h "$work" -p 5432 -U supabase_admin -d postgres -v ON_ERROR_STOP=1 -c "$1"
}
present=$(point_sql "SELECT pg_catalog.to_regclass('storage.objects') IS NOT NULL")
if [ "$present" = t ]; then
  echo 'SBI_POINT|objects'
  point_sql "SET search_path=pg_catalog;
    ` + objectRowsSQL + `"
else
  test "$present" = f
  echo 'SBI_POINT|absent'
fi
echo 'SBI_POINT|end'
`

func (Docker) verifyCatalog(ctx context.Context, b contracts.DatabaseBackup, src io.Reader, catalog *pointCatalog) error {
	w := &pointLines{catalog: catalog}
	return w.verified(runVerifier(ctx, b, src, nil, w, "drill"))
}

func runVerifier(ctx context.Context, b contracts.DatabaseBackup, src io.Reader, proof *ReplayEvidence, rows *pointLines, actions ...string) error {
	name := "sbi-verify-" + randomSuffix()
	script := verifyScript
	if rows != nil {
		script += pointCatalogScript
		if rows.catalog.r2 {
			// Also check the actual restored snapshot. An upload may have
			// started between the last live inventory and pg_basebackup.
			script += `
test "$(point_sql "SELECT NOT EXISTS (SELECT 1 FROM storage.s3_multipart_uploads)")" = t
`
		}
		if identity := rows.catalog.identity; identity != nil {
			// The nonce is freshly generated hex. No key or expected digest
			// is included in the process arguments or container environment.
			script += `
point_sql "SET search_path=pg_catalog;
  SELECT 'SBI_JWT|' ||
    coalesce(encode(sha256(convert_to('` + identity.nonce + `:' || current_setting('app.settings.jwt_secret',true),'UTF8')),'hex'),'-') || '|' ||
    coalesce(encode(sha256(convert_to('` + identity.nonce + `:' || current_setting('sbi.jwt_binding_v1',true),'UTF8')),'hex'),'-')"
`
		}
	}
	args := []string{"run", "--rm", "--name", name, "--interactive", "--pull=never", "--network", "none", "--log-driver", "none", "--user", "postgres",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--entrypoint", "/bin/sh", b.ImageID, "-ec", script, "verify", b.SystemID}
	c := exec.CommandContext(ctx, "docker", append(args, actions...)...)
	c.Stdin = src
	var buf limitedBuffer
	if proof != nil {
		c.Stdout = &buf
	}
	if rows != nil {
		c.Stdout = rows
	}
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = exec.CommandContext(cleanup, "docker", "container", "stop", "-t", "1", name).Run()
		}
		return ErrVerification
	}
	if proof != nil {
		return proof.parse(buf.data.String(), b)
	}
	return nil
}
func randomSuffix() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

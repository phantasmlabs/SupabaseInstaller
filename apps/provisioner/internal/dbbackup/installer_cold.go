package dbbackup

import (
	"archive/tar"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

// The reader has only read-only source mounts. It cannot start PostgreSQL.
// The database process runs in a second, disposable container that never
// receives those mounts. Never run the project's entrypoint or init scripts.
const readCold = `set -eu
export LC_ALL=C
cd /sbi
test ! -e data/postmaster.pid
test ! -e data/standby.signal
test ! -e data/recovery.signal
test "$(cat data/PG_VERSION)" = 17
test "$(pg_controldata data | awk -F ': *' '/^Database system identifier:/ {print $2}')" = "$1"
test "$(pg_controldata data | awk -F ': *' '/^Database cluster state:/ {print $2}')" = "shut down"
test -s config/pgsodium_root.key
test -z "$(find data/pg_tblspc -mindepth 1 -print -quit)"
before=$(sha256sum data/global/pg_control config/pgsodium_root.key)
tar -cf - data config
test "$before" = "$(sha256sum data/global/pg_control config/pgsodium_root.key)"
test ! -e data/postmaster.pid
`

// Require password authentication even if the original image allows local
// trust. Only the disposable copy receives a temporary HBA. PostgreSQL reads
// the persisted database binding with the same SQL as the online inspector.
const verifyCold = `set -eu
umask 077
export LC_ALL=C
work=$(mktemp -d)
cd "$work"
tar -xf -
chmod 0700 data
test "$(pg_controldata data | awk -F ': *' '/^Database system identifier:/ {print $2}')" = "$1"
test "$(pg_controldata data | awk -F ': *' '/^Database cluster state:/ {print $2}')" = "shut down"
test ! -e data/postmaster.pid
cp -R config/. /etc/postgresql-custom/
printf '%s\n' 'host postgres supabase_admin 127.0.0.1/32 scram-sha-256' > "$work/inspect.hba"
max=$(pg_controldata data | awk -F ': *' '/^[Mm]ax_connections setting/ {print $2}')
test -n "$max"
pg_ctl -s -D "$work/data" -l "$work/startup.log" -w -t 90 -o "-c config_file=/etc/postgresql/postgresql.conf -c data_directory=$work/data -c hba_file=$work/inspect.hba -c max_connections=$max -c archive_mode=off -c restore_command= -c archive_cleanup_command= -c recovery_end_command= -c shared_preload_libraries=pgsodium -c listen_addresses=127.0.0.1 -c port=5432 -c unix_socket_directories=$work -c primary_conninfo= -c max_logical_replication_workers=0 -c hot_standby=off" start
trap 'pg_ctl -s -D "$work/data" -m fast -w stop' EXIT
export PGPASSWORD="$(cat password)" PGCONNECT_TIMEOUT=4 PGSSLMODE=disable
psql -XqAtw -h 127.0.0.1 -p 5432 -d postgres -U supabase_admin -v ON_ERROR_STOP=1 -1 -f inspect.sql
`

// Sanitize every path and header, including the image-supplied tar stream.
// Do not let links, devices, duplicate paths or extra files become executable
// content in the isolated container. Neither the password nor SQL is hashed
// into the publicly reported inventory or sent in argv or Docker environment.
func coldArchive(src io.Reader, dst io.Writer, password, assertion string) (string, error) {
	if password == "" || strings.ContainsAny(password, "\x00\r\n") || assertion == "" {
		return "", ErrVerification
	}
	h := sha256.New()
	writer := tar.NewWriter(dst)
	records := map[string]string{}
	tr := tar.NewReader(src)
	seen := map[string]byte{}
	for {
		entry, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", ErrVerification
		}
		name := strings.TrimSuffix(entry.Name, "/")
		first, _, _ := strings.Cut(name, "/")
		if (first != "data" && first != "config") || !validPointPath(name) || seen[name] != 0 ||
			(entry.Typeflag != tar.TypeDir && entry.Typeflag != tar.TypeReg) ||
			name == "data/postmaster.pid" || name == "data/standby.signal" || name == "data/recovery.signal" ||
			strings.HasPrefix(name, "data/pg_tblspc/") || len(seen) >= 1000000 ||
			(path.Dir(name) != "." && seen[path.Dir(name)] != tar.TypeDir) {
			return "", ErrVerification
		}
		seen[name] = entry.Typeflag
		header := &tar.Header{Name: name, Typeflag: entry.Typeflag, Size: entry.Size, Mode: entry.Mode & 0700, ModTime: entry.ModTime}
		if writer.WriteHeader(header) != nil {
			return "", ErrVerification
		}
		fileHash := sha256.New()
		if _, err := io.Copy(io.MultiWriter(writer, fileHash), tr); err != nil {
			return "", ErrVerification
		}
		record, _ := json.Marshal([]any{entry.Typeflag, entry.Mode, entry.Size, entry.ModTime.Unix(), fileHash.Sum(nil)})
		records[name] = string(record)
	}
	// BusyBox tar has no --sort. Canonicalize the manifest in the verifier.
	if json.NewEncoder(h).Encode(records) != nil {
		return "", ErrVerification
	}
	for _, name := range []string{"data/global/pg_control", "data/PG_VERSION", "config/pgsodium_root.key"} {
		if seen[name] != tar.TypeReg {
			return "", ErrVerification
		}
	}
	if writer.Flush() != nil {
		return "", ErrVerification
	}
	seal := hex.EncodeToString(h.Sum(nil))
	for name, data := range map[string]string{"inspect.sql": assertion, "password": password} {
		if writer.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: 0600}) != nil {
			return "", ErrVerification
		}
		if _, err := io.WriteString(writer, data); err != nil {
			return "", ErrVerification
		}
	}
	return seal, writer.Close()
}

func inspectCold(ctx context.Context, runner Inspector, req InstallerRequest, dir, id, image string, keys contracts.ProjectSecrets) (string, error) {
	sql, err := runner.ColdInspectionSQL(ctx, req.Slug, req.ID, keys.JWTSecret, req.System)
	if err != nil || strings.Contains(dir, ",") {
		return "", ErrVerification
	}
	// Keep this value in memory only. Never log a Docker error response.
	raw, err := output(ctx, "inspect", "--format", "{{json .Config.Env}}", id)
	var settings []string
	if err != nil || json.Unmarshal([]byte(raw), &settings) != nil {
		return "", ErrVerification
	}
	count := 0
	for _, item := range settings {
		if value, ok := strings.CutPrefix(item, "POSTGRES_PASSWORD="); ok {
			count++
			if !hmac.Equal([]byte(value), []byte(keys.DatabasePassword)) {
				return "", ErrVerification
			}
		}
	}
	if count != 1 {
		return "", ErrVerification
	}
	vol := "supabase-manager-" + req.Slug + "_db-config"
	meta, err := output(ctx, "volume", "inspect", "--format", "{{.Driver}}|{{len .Options}}|{{.Mountpoint}}", vol)
	if err != nil || !strings.HasPrefix(meta, "local|0|/") {
		return "", ErrVerification
	}
	others, err := output(ctx, "ps", "-q", "--filter", "volume="+vol)
	if err != nil || others != "" {
		return "", ErrVerification
	}
	name := "sbi-cold-" + randomSuffix()
	cmd := func(suffix string, args ...string) *exec.Cmd {
		base := []string{"run", "--rm", "--pull=never", "--network", "none", "--log-driver", "none", "--user", "postgres",
			"--name", name + suffix, "--label", "io.supabase-installer.cold=" + name,
			"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--entrypoint", "/bin/sh"}
		return exec.CommandContext(ctx, "docker", append(base, args...)...)
	}
	reader := cmd("-read", "--read-only",
		"--mount", "type=bind,src="+filepath.Join(dir, "volumes/db/data")+",dst=/sbi/data,readonly",
		"--mount", "type=volume,src="+vol+",dst=/sbi/config,readonly,volume-nocopy",
		image, "-ec", readCold, "reader", req.System)
	copy := cmd("-verify", "--interactive", image, "-ec", verifyCold, "verify", req.System)
	out, err := reader.StdoutPipe()
	if err != nil {
		return "", ErrVerification
	}
	defer out.Close()
	in, err := copy.StdinPipe()
	if err != nil {
		return "", ErrVerification
	}
	defer in.Close()
	var result limitedBuffer
	copy.Stdout = &result
	defer func() {
		if ctx.Err() == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, suffix := range []string{"-read", "-verify"} {
			ref, e := output(cleanup, "ps", "-q", "--no-trunc", "--filter", "name=^/"+name+suffix+"$", "--filter", "label=io.supabase-installer.cold="+name)
			if e == nil && dockerID.MatchString(ref) {
				_, _ = output(cleanup, "stop", "-t", "2", ref)
			}
		}
	}()
	if err = reader.Start(); err != nil {
		return "", ErrVerification
	}
	if err = copy.Start(); err != nil {
		out.Close()
		_ = reader.Wait()
		return "", ErrVerification
	}
	seal, err := coldArchive(out, in, keys.DatabasePassword, sql)
	if err == nil {
		_, err = io.Copy(io.Discard, out)
	}
	out.Close()
	if errors.Join(err, in.Close(), reader.Wait(), copy.Wait()) != nil || strings.TrimSpace(result.data.String()) != "SBI_BOUND" {
		return "", ErrVerification
	}
	if _, err := runner.ColdInspectionSQL(ctx, req.Slug, req.ID, keys.JWTSecret, req.System); err != nil {
		return "", ErrVerification
	}
	return seal, nil
}

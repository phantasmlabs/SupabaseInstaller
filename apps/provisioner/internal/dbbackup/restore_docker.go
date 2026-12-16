package dbbackup

import (
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"time"
)

const restoreLabel = "io.supabase-installer.recovery"
const restoreMount = "/sbi-recovery"

// No caller-provided volume, bind mount, runtime name, project network,
// Compose service, environment file, host port or PostgreSQL command.
func (rec Recovery) volumeOK(ctx context.Context) bool {
	if !dockerID.MatchString(rec.Volume) || !recoveryID.MatchString(rec.ID) {
		return false
	}
	const format = `{{.Name}}|{{.Driver}}|{{index .Labels "io.supabase-installer.recovery"}}|{{len .Options}}`
	got, err := output(ctx, "volume", "inspect", "--format", format, rec.Volume)
	return err == nil && got == rec.Volume+"|local|"+rec.ID+"|0"
}

func (rec *Recovery) allocate(ctx context.Context) error {
	// Omit the name so the daemon creates a fresh empty local volume.
	vol, err := output(ctx, "volume", "create", "--driver", "local", "--label", restoreLabel+"="+rec.ID)
	if err != nil || !dockerID.MatchString(vol) {
		return ErrStorage
	}
	rec.Volume = vol
	if !rec.volumeOK(ctx) {
		return ErrStorage
	}
	return nil
}

func (rec Recovery) runArgs(name string) []string {
	return rec.mountArgs(name, false)
}

func (rec Recovery) mountArgs(name string, readOnly bool) []string {
	mount := "type=volume,source=" + rec.Volume + ",target=" + restoreMount + ",volume-nocopy"
	if readOnly {
		mount += ",readonly"
	}
	return []string{"run", "--rm", "--pull=never", "--network", "none", "--log-driver", "none",
		"--security-opt", "no-new-privileges:true", "--cap-drop", "ALL", "--name", name,
		"--label", restoreLabel + "=" + rec.ID, "--mount", mount,
		"--entrypoint", "/bin/sh"}
}

const bootstrapVolume = `set -eu
cd /sbi-recovery
test -z "$(ls -A)"
chmod 0700 .
chown postgres:postgres .
`

// The signed receipt binds all db-config bytes and paths. A regular-file
// whitelist also keeps symlinks and device files out of the runtime copy.
// Both supported images supply bash and NUL-safe find/sort. Fail closed on
// any traversal or read error, even midway through the pipeline.
const configDigest = `
bad=$(find config ! -type d ! \( -type f -links 1 \) -print -quit)
test -z "$bad"
digest=$(LC_ALL=C /bin/bash -eo pipefail -c '
 find config -print0 | sort -z | while IFS= read -r -d "" f; do
  printf "%s\0" "$f"
  if test -d "$f"; then printf "dir\0"; else sha256sum < "$f" || exit 1; fi
 done | sha256sum
')
digest=${digest%% *}
`

// copyTree created the authenticated tar from regular files and directories
// only. Its contents were verified, including the physical cluster ID, by
// VerifyPointIdentity. No database init scripts run on this recovery path.
const loadVolume = `set -eu
umask 077
cd /sbi-recovery
test -z "$(ls -A)"
tar -xf -
test "$(cat data/PG_VERSION)" = 17
test -s config/pgsodium_root.key
test ! -e data/standby.signal
test ! -e data/recovery.signal
test ! -e data/postmaster.pid
chmod 0700 data
test "$(LC_ALL=C pg_controldata data | awk -F ': *' '/Database system identifier/ {print $2}')" = "$1"
pg_verifybackup data >/dev/null
printf '%s\n' "$2" > .recovery
sha256sum config/pgsodium_root.key > .key-check
initdb --sync-only -D /sbi-recovery >/dev/null
` + configDigest + `
printf '%s\n' "$digest"
`

func (rec *Recovery) loadDatabase(ctx context.Context, replay ...string) func(io.Reader) error {
	return func(src io.Reader) error {
		if !rec.volumeOK(ctx) {
			return ErrStorage
		}
		prepare := append(rec.runArgs(rec.name()+"-prepare"), "--cap-add", "CHOWN", "--user", "root", rec.Backup.ImageID, "-ec", bootstrapVolume)
		if _, err := output(ctx, prepare...); err != nil {
			return ErrStorage
		}
		load := append(rec.runArgs(rec.name()+"-load"), "--interactive", "--user", "postgres", rec.Backup.ImageID, "-ec", loadVolume, "restore", rec.Backup.SystemID, rec.ID)
		if rec.PITR != nil {
			if len(replay) != 4 {
				return errInvalid
			}
			load = append(rec.runArgs(rec.name()+"-load"), "--interactive", "--user", "postgres", rec.Backup.ImageID, "-ec", pitrVolume, "restore", rec.Backup.SystemID)
			load = append(load, replay...)
			load = append(load, rec.ID)
		}
		cmd := exec.CommandContext(ctx, "docker", load...)
		cmd.Stdin = src
		var out limitedBuffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return ErrVerification
		}
		digest := strings.TrimSpace(out.data.String())
		if rec.PITR != nil {
			if rec.PITR.Replay.parse(digest, rec.Backup) != nil || !rec.PITR.valid(rec.Backup) {
				return ErrVerification
			}
			_, digest, _ = strings.Cut(digest, "SBI_CONFIG|")
		}
		if !dockerID.MatchString(digest) {
			return ErrVerification
		}
		rec.ConfigSHA256 = digest
		return nil
	}
}

// Legacy receipts can still restart with the original key and role checks.
// An explicit verify operation requires the signed full configuration digest.
const checkVolume = `set -eu
umask 077
cd /sbi-recovery
for f in .recovery .key-check data/PG_VERSION data/global/pg_control config/pgsodium_root.key; do
 test -f "$f" && test ! -L "$f" || exit 1
done
test ! -L data/global
test ! -L data/standby.signal
test ! -L data/recovery.signal
test "$(cat .recovery)" = "$2"
test "$(cat data/PG_VERSION)" = 17
test -s config/pgsodium_root.key
test ! -e data/standby.signal
test ! -e data/recovery.signal
test ! -L data
test ! -L config
test ! -L config/pgsodium_root.key
test "$(sha256sum config/pgsodium_root.key)" = "$(cat .key-check)"
if test -n "$3"; then
` + configDigest + `
 test "$digest" = "$3"
fi
test "$(LC_ALL=C pg_controldata data | awk -F ': *' '/Database system identifier/ {print $2}')" = "$1"
`
const verifyVolume = checkVolume + `
test ! -e data/postmaster.pid
test ! -L data/postmaster.pid
test "$(LC_ALL=C pg_controldata data | awk -F ': *' '/^Database cluster state:/ {print $2}')" = "shut down"
`
const startVolume = checkVolume + `
cp -R config/. /etc/postgresql-custom/
max=$(LC_ALL=C pg_controldata data | awk -F ': *' '/^[Mm]ax_connections setting/ {print $2}')
test -n "$max"
exec postgres -D /sbi-recovery/data -c config_file=/etc/postgresql/postgresql.conf \
  -c data_directory=/sbi-recovery/data -c max_connections="$max" -c port=5432 \
  -c listen_addresses= -c unix_socket_directories=/tmp -c archive_mode=off \
  -c shared_preload_libraries=pgsodium -c restore_command= -c primary_conninfo= \
  -c archive_cleanup_command= -c recovery_end_command= -c hot_standby=off \
  -c max_logical_replication_workers=0 -c logging_collector=off
`

func (rec Recovery) find(ctx context.Context, name string) (string, error) {
	id, err := output(ctx, "container", "ls", "--all", "--quiet", "--no-trunc", "--filter", "name=^/"+name+"$")
	if err != nil || id == "" {
		return "", err
	}
	if !dockerID.MatchString(id) {
		return "", ErrVerification
	}
	const format = `{{.Name}}|{{.Image}}|{{index .Config.Labels "io.supabase-installer.recovery"}}|{{.HostConfig.NetworkMode}}|{{len .HostConfig.PortBindings}}|{{json .Mounts}}`
	info, err := output(ctx, "container", "inspect", "--format", format, id)
	prefix := "/" + name + "|" + rec.Backup.ImageID + "|" + rec.ID + "|none|0|"
	var mounts []struct{ Type, Name, Destination string }
	raw, ok := strings.CutPrefix(info, prefix)
	if err != nil || !ok || json.Unmarshal([]byte(raw), &mounts) != nil {
		return "", ErrVerification
	}
	bound := false
	for _, m := range mounts {
		if m.Type != "volume" {
			return "", ErrVerification
		}
		if m.Destination == restoreMount && m.Name == rec.Volume {
			bound = true
		}
	}
	if !bound {
		return "", ErrVerification
	}
	return id, nil
}

const recoveryProbe = `set -eu
for i in $(seq 1 240); do
 if pg_isready -q -h /tmp -U supabase_admin -d postgres; then break; fi
 sleep .5
done
psql -XAtqw -h /tmp -p 5432 -U supabase_admin -d postgres -v ON_ERROR_STOP=1 -c "
SET search_path=pg_catalog;
SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()
AND current_setting('listen_addresses')='' AND current_setting('archive_mode')='off'
AND current_setting('data_directory')='/sbi-recovery/data'
AND to_regprocedure('auth.uid()') IS NOT NULL AND to_regprocedure('auth.role()') IS NOT NULL
AND to_regnamespace('graphql_public') IS NOT NULL;
BEGIN; CREATE TEMP TABLE sbi_read_write(id integer); INSERT INTO sbi_read_write VALUES(17); SELECT id FROM sbi_read_write; ROLLBACK;"
`

func (rec Recovery) verifyArgs() ([]string, error) {
	if !dockerID.MatchString(rec.ConfigSHA256) {
		return nil, ErrVerification
	}
	return append(rec.mountArgs(rec.name()+"-verify", true), "--user", "postgres", rec.Backup.ImageID, "-ec", verifyVolume, "verify", rec.Backup.SystemID, rec.ID, rec.ConfigSHA256), nil
}

func (rec Recovery) run(ctx context.Context, action string) (RecoveryStatus, error) {
	var empty RecoveryStatus
	if !rec.volumeOK(ctx) {
		return empty, ErrStorage
	}
	name := rec.name()
	id, err := rec.find(ctx, name)
	if err != nil {
		return empty, ErrVerification
	}
	if action == "verify" {
		if id != "" {
			return empty, ErrBusy
		}
		args, err := rec.verifyArgs()
		if err != nil {
			return empty, err
		}
		if _, err := output(ctx, args...); err != nil {
			return empty, ErrVerification
		}
		return RecoveryStatus{Recovery: rec, Container: name, State: "stopped"}, nil
	}
	created := false
	launch := startVolume
	if action == "start-drill" {
		// Applications share this network namespace with no interfaces except loopback.
		// Never repurpose an existing database or a database-only PITR target.
		if rec.Format != recoveryFormat || id != "" {
			return empty, ErrBusy
		}
		launch = strings.Replace(startVolume, "listen_addresses= ", "listen_addresses=127.0.0.1 ", 1)
		action = "start"
	}
	if action == "start" && id == "" {
		args := append(rec.runArgs(name), "--detach", "--stop-signal", "SIGINT", "--user", "postgres", rec.Backup.ImageID, "-ec", launch, "restore", rec.Backup.SystemID, rec.ID, rec.ConfigSHA256)
		launched, e := output(ctx, args...)
		id, err = rec.find(ctx, name)
		if e != nil || err != nil || id == "" || launched != id {
			if dockerID.MatchString(launched) {
				rec.stopOwn(name)
			}
			return empty, ErrVerification
		}
		created = true
	}
	if action == "stop" && id != "" {
		if !rec.stop(ctx, name, id) {
			return empty, ErrStorage
		}
		id = ""
	}
	status := RecoveryStatus{Recovery: rec, Container: name, State: "stopped"}
	if id != "" {
		check, cancel := context.WithTimeout(ctx, 130*time.Second)
		defer cancel()
		out, e := output(check, "exec", "--user", "postgres", id, "/bin/sh", "-ec", recoveryProbe)
		if e != nil || out != rec.Backup.SystemID+"\n17" {
			if created {
				rec.stopOwn(name)
			}
			return empty, ErrVerification
		}
		status.State = "running"
	}
	return status, nil
}

// The daemon may still be removing the --rm container when stop returns.
// Do not publish or permit the next start until its name is free.
func (rec Recovery) stop(ctx context.Context, name, id string) bool {
	if _, err := output(ctx, "container", "stop", "-t", "30", id); err != nil {
		return false
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		found, err := output(wait, "container", "ls", "--all", "--quiet", "--no-trunc", "--filter", "name=^/"+name+"$")
		if err != nil || found == "" || found != id {
			return err == nil && found == ""
		}
		select {
		case <-wait.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (rec Recovery) stopOwn(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	if id, err := rec.find(ctx, name); err == nil && id != "" {
		rec.stop(ctx, name, id)
	}
}

func (rec Recovery) abandon(ctx context.Context) {
	for _, suffix := range []string{"-prepare", "-load", ""} {
		rec.stopOwn(rec.name() + suffix)
	}
	if rec.volumeOK(ctx) {
		_, _ = output(ctx, "volume", "rm", rec.Volume)
	}
}

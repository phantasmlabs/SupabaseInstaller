package hapgprimary

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const RewindStageLabel = "io.supabase-manager.ha.rewind-stage"

var ErrRewindCapture = errors.New("detached rewind snapshot not confirmed")

// RewindStage is a trusted local restore provider's receipt, never an HTTP
// parameter. The provider must supply a cleanly stopped, postgres-owned copy
// and retain exclusive control of the staging volume throughout capture.
type RewindStage struct {
	Leader            LeaderTerm
	ID, ControlSHA256 string
}

// Volume gives the restore provider the staging name and label value. The
// separate namespace prevents the staged copy from being used by DryRunRewind.
func (s RewindStage) Volume() (string, string) {
	name, pin := RewindSnapshot(s).Volume()
	if name == "" {
		return "", ""
	}
	return s.Leader.Scope + "-rewind-stage-" + s.ID, pin
}

// CaptureRewindSnapshot runs under the workspace lock. It never connects to
// PostgreSQL or stops a writer. Re-observe the leader after this potentially
// lengthy operation before passing the receipt to DryRunRewind. On error the
// returned name identifies a possible partial volume for manual inspection.
func (r Runner) CaptureRewindSnapshot(ctx context.Context, s RewindStage) (RewindSnapshot, string, error) {
	return r.captureRewindSnapshot(ctx, s, docker)
}

func (r Runner) captureRewindSnapshot(ctx context.Context, s RewindStage, run command) (RewindSnapshot, string, error) {
	var empty RewindSnapshot
	src, pin := s.Volume()
	if src == "" || !digest.MatchString(r.Image) || ctx.Err() != nil {
		return empty, "", ErrRewindCapture
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	raw, err := run(ctx, nil, "image", "inspect", "--format", "{{json .}}", r.Image)
	var img struct {
		ID     string
		Config struct{ Volumes map[string]any }
	}
	if err != nil || json.Unmarshal(raw, &img) != nil || img.ID != r.Image || len(img.Config.Volumes) > 0 {
		return empty, "", ErrRewindCapture
	}
	detached := func(name, key, value string) bool { return detachedRewindVolume(ctx, run, name, key, value) }
	if !detached(src, RewindStageLabel, pin) {
		return empty, "", ErrRewindCapture
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	result := RewindSnapshot{Leader: s.Leader, ControlSHA256: s.ControlSHA256, ID: fmt.Sprintf("%x", nonce)}
	dst, binding := result.Volume()
	raw, err = run(ctx, nil, "volume", "create", "--driver", "local", "--label", RewindSnapshotLabel+"="+binding, dst)
	if err != nil || string(raw) != dst+"\n" || !detached(dst, RewindSnapshotLabel, binding) || !detached(src, RewindStageLabel, pin) {
		return empty, dst, ErrRewindCapture
	}
	raw, err = run(ctx, nil, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--cap-add=SETUID", "--cap-add=SETGID", "--log-driver=none", "--security-opt=no-new-privileges", "--no-healthcheck", "--user", "0", "--entrypoint", "/bin/bash",
		"--mount", "type=volume,src="+src+",dst=/stage,volume-nocopy,readonly",
		"--mount", "type=volume,src="+dst+",dst=/snapshot,volume-nocopy", r.Image, "-euc", captureRewind, "capture", "/stage", "/snapshot", s.Leader.SystemID, fmt.Sprint(s.Leader.Timeline), s.ControlSHA256)
	if err != nil || string(raw) != s.ControlSHA256+"\n" || !detached(dst, RewindSnapshotLabel, binding) || !detached(src, RewindStageLabel, pin) {
		return empty, dst, ErrRewindCapture
	}
	return result, dst, nil
}

const captureRewind = `set -o pipefail
shopt -s nullglob dotglob
entries=("$2"/*)
test "${#entries[@]}" -eq 0
chmod 0700 "$2"
chown postgres:postgres "$2"
exec su-exec postgres /bin/bash -euc '
set -o pipefail
export LC_ALL=C
umask 077
src=$1
dst=$2
check() {
 d=$1
 invalid=$(find "$d" ! -type d ! \( -type f -links 1 \) -print | wc -c)
 test "$invalid" -eq 0
 for p in postmaster.pid standby.signal recovery.signal backup_label; do test ! -e "$d/$p"; done
 test -d "$d/pg_wal"
 test -d "$d/pg_tblspc"
 tablespace=$(find "$d/pg_tblspc" -mindepth 1 -print | wc -c)
 test "$tablespace" -eq 0
 test "$(cat "$d/PG_VERSION")" = 17
 test "$(sha256sum "$d/global/pg_control" | cut -d " " -f1)" = "$4"
 if test "$3" -gt 1; then test -s "$d/pg_wal/$(printf "%08X" "$3").history"; fi
 control=$(pg_controldata "$d" 2>&1)
 case "$control" in *WARNING*|*warning*|*ERROR*|*error*) exit 1;; esac
 printf "%s\n" "$control" | grep -E "^Database system identifier: +$2$" >/dev/null
 printf "%s\n" "$control" | grep -E "^Database cluster state: +shut down$" >/dev/null
 printf "%s\n" "$control" | grep -E "^Latest checkpoint.s TimeLineID: +$3$" >/dev/null
}
check "$src" "$3" "$4" "$5"
cp -a "$src/." "$dst/"
check "$dst" "$3" "$4" "$5"
diff -qr "$src" "$dst" >/dev/null
sync -f "$dst"
printf "%s\n" "$5"
' copy "$@"`

func detachedRewindVolume(ctx context.Context, run command, name, key, value string) bool {
	raw, err := run(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
	var v struct {
		Name, Driver, Scope string
		Labels, Options     map[string]string
	}
	if err != nil || json.Unmarshal(raw, &v) != nil || v.Name != name || v.Driver != "local" || v.Scope != "local" || len(v.Options) != 0 || v.Labels[key] != value {
		return false
	}
	raw, err = run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+name)
	return err == nil && len(raw) == 0 && ctx.Err() == nil
}

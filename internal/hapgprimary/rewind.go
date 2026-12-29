package hapgprimary

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

var (
	ErrRewindTarget       = errors.New("offline former primary not verified")
	ErrRewindPrerequisite = errors.New("rewind requires data checksums or WAL hints")
)

// RewindReport is only a short-lived preflight for a later read-only dry run.
// It cannot prove WAL availability, common ancestry, or safe data replacement.
type RewindReport struct {
	previous                 LeaderTerm
	leaderSeat               string
	strict, checksums, hints bool
	started, expires         time.Time
}

func (d RewindReport) Checksums() bool { return d.checksums }
func (d RewindReport) WALHints() bool  { return d.hints }

func (d RewindReport) AllowDryRun(leader LeaderObservation, proof *HandoffEvidence) error {
	now := time.Now()
	if now.Before(d.started) || now.Sub(d.started) >= leaderLifetime || !now.Before(d.expires) || leader.term.Seat != d.leaderSeat || leader.strict != d.strict || leader.term.Seat == d.previous.Seat {
		return ErrRewindTarget
	}
	if err := leader.ready(d.previous, proof, now); err != nil {
		return err
	}
	if !d.checksums && !d.hints {
		return ErrRewindPrerequisite
	}
	return nil
}

// InspectOldPrimary runs under the Agent's existing workspace lock on the
// former writer. The request names the new leader, never the volume owner.
// It mounts neither credentials from the Agent nor a network interface.
func (r Runner) InspectOldPrimary(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm) (RewindReport, error) {
	return r.inspectOldPrimary(ctx, q, previous, docker)
}

// The marker includes the original absolute path hashed by sha256sum, so
// retain the original config mount name even in the isolated diagnostic.
const rewindProbe = `set -o pipefail
data=$1
config=$2
marker=$config/$3
key=$config/pgsodium_root.key
for path in "$data/global" "$data/global/pg_control" "$data/PG_VERSION" "$marker" "$key"; do
 test ! -L "$path"
done
for path in "$data/postmaster.pid" "$data/standby.signal" "$data/recovery.signal" "$data/backup_label" "$marker.pending"; do
 test ! -e "$path"
 test ! -L "$path"
done
test -f "$data/PG_VERSION"
test "$(cat "$data/PG_VERSION")" = 17
test -f "$data/global/pg_control"
test -f "$marker"
test -f "$key"
test "$(wc -c <"$key")" -eq 64
test "$(cat "$marker")" = "$4 $5 $(sha256sum "$key")"
control=$(LC_ALL=C pg_controldata "$data" 2>&1)
case "$control" in *WARNING*|*warning*|*ERROR*|*error*) exit 1;; esac
printf '%s\n' "$control"`

func (r Runner) inspectOldPrimary(ctx context.Context, q contracts.HASwitchRequest, previous LeaderTerm, run command) (RewindReport, error) {
	var empty RewindReport
	now := time.Now()
	w := q.DCS.Workspace
	if ctx.Err() != nil || !q.ValidAt(now) || q.Action != "inspect" || !previous.valid() || previous.SystemID != q.SystemID || previous.Scope != w.Scope || previous.Seat != w.Seat || q.Leader == w.Seat || !digest.MatchString(r.Image) {
		return empty, ErrRewindTarget
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	ownerKey, config, marker := standbyOwner, "/standby-config", ".ha-standby"
	var binding string
	if w.Seat == "A" {
		if !digest.MatchString(r.SeedImage) {
			return empty, ErrRewindTarget
		}
		ownerKey, config, marker = "io.supabase-manager.ha.seed", "/seed-config", ".ha-seed"
		// Must match hapgseed.binding; the original seed image is part of the pin.
		binding = fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{"seed-v1", r.SeedImage, q.SeedID, w.ID, w.SHA256, w.Scope, w.NodeID, w.ManifestSHA256}, "\x00"))))
	} else {
		binding = standbyBinding(contracts.HAStandbyRequest{DCS: q.DCS, SeedID: q.SeedID, SystemID: q.SystemID})
	}
	raw, err := run(ctx, nil, "image", "inspect", "--format", "{{json .}}", r.Image)
	var img struct {
		ID     string
		Config struct{ Volumes map[string]any }
	}
	if err != nil || json.Unmarshal(raw, &img) != nil || img.ID != r.Image || len(img.Config.Volumes) > 0 {
		return empty, ErrRewindTarget
	}
	args := []string{"run", "--rm", "--pull=never", "--read-only", "--network=none", "--log-driver=none", "--security-opt=no-new-privileges", "--no-healthcheck", "--entrypoint", "/bin/bash"}
	const data = "/var/lib/postgresql/data"
	for i, kind := range []string{"data", "config"} {
		name := w.Scope + "-" + kind + "-" + strings.ToLower(w.Seat)
		raw, err = run(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
		var v struct {
			Name, Driver, Scope string
			Labels, Options     map[string]string
		}
		if err != nil || json.Unmarshal(raw, &v) != nil || v.Name != name || v.Driver != "local" || v.Scope != "local" || len(v.Options) != 0 || v.Labels[ownerKey] != binding {
			return empty, ErrRewindTarget
		}
		raw, err = run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+name)
		if err != nil || len(raw) != 0 {
			return empty, ErrRewindTarget
		}
		args = append(args, "--mount", "type=volume,src="+name+",dst="+[]string{data, config}[i]+",volume-nocopy,readonly")
	}
	args = append(args, r.Image, "-euc", rewindProbe, "inspect", data, config, marker, binding, q.SystemID)
	raw, err = run(ctx, nil, args...)
	if err != nil || ctx.Err() != nil || len(raw) > 16384 || !q.ValidAt(time.Now()) {
		return empty, ErrRewindTarget
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if _, exists := values[k]; exists {
			return empty, ErrRewindTarget
		}
		values[k] = strings.TrimSpace(v)
	}
	sums, hints := values["Data page checksum version"], values["wal_log_hints setting"]
	if values["Database system identifier"] != previous.SystemID || values["Database cluster state"] != "shut down" || values["Latest checkpoint's TimeLineID"] != strconv.FormatUint(uint64(previous.Timeline), 10) || (sums != "0" && sums != "1") || (hints != "on" && hints != "off") {
		return empty, ErrRewindTarget
	}
	return RewindReport{previous: previous, leaderSeat: q.Leader, strict: w.Replication == "strict_sync", checksums: sums == "1", hints: hints == "on", started: now, expires: q.DCS.Trust.ExpiresAt}, nil
}

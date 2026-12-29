package hapgprimary

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

//go:embed clone.sh
var cloneScript string

//go:embed standby.py
var standbyBody string

var standbyCheck = restScript + "\n" + standbyBody

const standbyOwner = "io.supabase-manager.ha.standby"

// The Agent determines intent while holding the workspace lock. Never infer
// permission to clone from missing files on a previously claimed pair. Run
// this guard before publishing either the root key or Patroni configuration.
const standbyGuard = `IFS= read -r mode
case "$mode" in
    standby_clone)
        test -d "$PGDATA" && test -d "$config" || exit 1
        shopt -s nullglob dotglob
        entries=("$PGDATA"/* "$config"/*)
        test "${#entries[@]}" -eq 0
        ;;
    rejoin)
        for file in "$PGDATA/global" "$PGDATA/PG_VERSION" "$PGDATA/global/pg_control" "$PGDATA/standby.signal" "$config/.ha-standby" "$config/pgsodium_root.key"; do
            test ! -L "$file"
        done
        test -d "$PGDATA/global"
        test -f "$PGDATA/PG_VERSION"
        test "$(cat "$PGDATA/PG_VERSION")" = 17
        test -f "$PGDATA/global/pg_control"
        test -f "$PGDATA/standby.signal"
        test -f "$config/.ha-standby"
        test -f "$config/pgsodium_root.key"
        for file in "$PGDATA/postmaster.pid" "$PGDATA/recovery.signal" "$config/.ha-standby.pending"; do
            test ! -e "$file"
            test ! -L "$file"
        done
        LC_ALL=C pg_controldata "$PGDATA" | grep -E '^Database cluster state: +shut down in recovery$' >/dev/null
        ;;
    *) exit 1 ;;
esac`

const standbyLoad = `umask 077
set -o pipefail
test "$PGDATA" = /var/lib/postgresql/data
config=/standby-config
` + standbyGuard + `

cd /run/supabase-ha
test ! -e patroni.json
IFS= read -r key
printf "%s" "$key" | base64 -d >root.key
cat >pending
mv pending patroni.json`
const exportKey = `set -o pipefail
cd /etc/postgresql-custom
test -f pgsodium_root.key
test ! -L pgsodium_root.key
test -f .ha-seed
test ! -L .ha-seed
test "$(wc -c <pgsodium_root.key)" -eq 64
read -r proof system checksum path <.ha-seed
test "$system" = "$1"
test "$checksum" = "$(sha256sum pgsodium_root.key | cut -d ' ' -f1)"
cat pgsodium_root.key`

func (r Runner) Standby(ctx context.Context, q contracts.HAStandbyRequest) ([]byte, error) {
	return r.standby(ctx, q, docker)
}

func standbyBinding(q contracts.HAStandbyRequest) string {
	w := q.DCS.Workspace
	h := sha256.Sum256([]byte(strings.Join([]string{"standby-v1", w.Scope, w.ID, w.SHA256, w.Seat, w.NodeID, w.ManifestSHA256, q.SeedID, q.SystemID}, "\x00")))
	return hex.EncodeToString(h[:])
}

func (r Runner) standby(ctx context.Context, q contracts.HAStandbyRequest, run command) ([]byte, error) {
	if ctx.Err() != nil || !q.ValidAt(time.Now()) || !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") {
		return nil, unavailable
	}
	p := contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS, Action: q.Action, Password: q.Password}
	m := r.member(p)
	if q.Action == "export" {
		p.Action = "check"
		if err := r.apply(ctx, p, run, r.offline); err != nil {
			return nil, unavailable
		}
		raw, err := run(ctx, nil, "container", "ls", "--no-trunc", "--filter", "label="+owner+"="+m.label, "--format", "{{.ID}}")
		id := strings.TrimSpace(string(raw))
		if err != nil || !dockerID.MatchString(id) {
			return nil, unavailable
		}
		c, ok := m.inspect(ctx, run, id)
		if !ok || !c.State.Running || !m.environment(ctx, run) || !m.matches(c) {
			return nil, unavailable
		}
		key, err := run(ctx, nil, "container", "exec", id, "/bin/bash", "-euc", exportKey, "export", q.SystemID)
		if err != nil || !contracts.ValidHARootKey(key) {
			clear(key)
			return nil, unavailable
		}
		return key, nil
	}
	w := q.DCS.Workspace
	if q.Action != "stop" {
		info, err := os.Lstat(filepath.Join(r.Root, ".ha-trust-"+w.NodeID, q.DCS.Trust.ID, "postgres"))
		if err != nil || !info.IsDir() {
			return nil, unavailable
		}
	}
	m.asStandby(q)
	var mode string
	volumes := func(ctx context.Context, _ contracts.HAPrimaryRequest) error {
		if q.Action == "stop" {
			return nil
		}
		var err error
		mode, err = r.standbyVolumes(ctx, q, m.mounts[:2], run)
		return err
	}
	payload := func() ([]byte, error) {
		if mode != "standby_clone" && mode != "rejoin" {
			return nil, unavailable
		}
		cfg, err := r.config(p)
		if err != nil {
			return nil, err
		}
		defer clear(cfg)
		b := make([]byte, 0, len(mode)+len(cfg)+2+base64.StdEncoding.EncodedLen(len(q.RootKey)))
		b = append(b, mode...)
		b = append(b, '\n')
		b = base64.StdEncoding.AppendEncode(b, q.RootKey)
		b = append(b, '\n')
		return append(b, cfg...), nil
	}
	return nil, m.run(ctx, p, run, volumes, payload, r.load(standbyLoad), standbyCheck, 105*time.Second)
}

// The caller holds the workspace lock. Claim the pair before creating either
// volume. Losing even both disks can never authorize another initial clone.
func (r Runner) standbyVolumes(ctx context.Context, q contracts.HAStandbyRequest, volumes []mount, run command) (string, error) {
	w := q.DCS.Workspace
	parent, err := haagentfs.OpenRoot(r.Root)
	if err != nil {
		return "", unavailable
	}
	defer unix.Close(parent)
	dir, err := haagentfs.PrivateDir(parent, ".ha-work-"+w.NodeID, false)
	if err != nil {
		return "", unavailable
	}
	defer unix.Close(dir)
	name := w.ID + ".pgstandby"
	binding := standbyBinding(q)
	proof, err := haagentfs.ReadFile(dir, name, 64)
	if err != nil || proof != nil && string(proof) != binding {
		return "", unavailable
	}
	for _, v := range volumes {
		out, err := run(ctx, nil, "volume", "ls", "--quiet", "--filter", "name=^"+v.Source+"$")
		if err != nil {
			return "", unavailable
		}
		found := strings.TrimSpace(string(out))
		if proof == nil {
			if found != "" {
				return "", unavailable
			}
		} else if found != v.Source || !ownedStandby(ctx, run, v.Source, binding) {
			return "", unavailable
		}
		out, err = run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+v.Source)
		if err != nil || len(bytes.TrimSpace(out)) != 0 {
			return "", unavailable
		}
	}
	if proof != nil {
		return "rejoin", nil
	}
	if q.Action == "probe" {
		return "", nil
	}
	if q.Action != "start" || ctx.Err() != nil || haagentfs.PublishFile(dir, dir, name, []byte(binding)) != nil {
		return "", unavailable
	}
	for _, v := range volumes {
		raw, err := run(ctx, nil, "volume", "create", "--driver", "local", "--label", standbyOwner+"="+binding, v.Source)
		if err != nil || strings.TrimSpace(string(raw)) != v.Source || !ownedStandby(ctx, run, v.Source, binding) {
			return "", unavailable
		}
	}
	return "standby_clone", nil
}

func ownedStandby(ctx context.Context, run command, name, proof string) bool {
	out, err := run(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
	var v struct {
		Name, Driver, Scope string
		Labels, Options     map[string]string
	}
	return err == nil && json.Unmarshal(out, &v) == nil && v.Name == name && v.Driver == "local" && v.Scope == "local" && len(v.Options) == 0 && v.Labels[standbyOwner] == proof
}

func (m *member) asStandby(q contracts.HAStandbyRequest) {
	w := q.DCS.Workspace
	binding := standbyBinding(q)
	hash := sha256.Sum256([]byte(m.label + "\x00" + q.ID + "\x00" + binding))
	m.label = hex.EncodeToString(hash[:])
	m.owner = standbyOwner
	m.args = []string{"-euc", cloneScript + "\n" + startScript, "clone", q.SystemID, binding}
	suffix := strings.ToLower(w.Seat)
	m.mounts[0].Source = w.Scope + "-data-" + suffix
	m.mounts[1].Source = w.Scope + "-config-" + suffix
	m.mounts[1].Target = "/standby-config"
}

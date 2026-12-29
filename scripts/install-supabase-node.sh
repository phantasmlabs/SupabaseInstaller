#!/usr/bin/env bash
set -euo pipefail
set +x
umask 077

usage() {
  cat <<'HELP'
Usage: sudo ./scripts/install-supabase-node.sh ACTION [options]

  k3s ACTION           Optional Linux K3s runtime, separate from Agent enrollment.
                       Use k3s --help for offline setup, join and application releases.
  prepare --id NAME --address PRIVATE_IP:PORT  Print ID, address and fingerprint.
  join --manager https://MANAGER [--ca-file PATH]
                                             Read a single invitation from stdin and start.
  start                                      Restart using the enrolled identity.
  stop                                       Stop and remove only this Agent container.

  --state-dir PATH     Private host directory (default /var/lib/supabase-manager-node).
  --project-root PATH  Host project directory (default /opt/supabase-manager/projects).
  --image IMAGE        Use a prebuilt provisioner image. Otherwise prepare builds locally.

Options for join and start:
  --runtime            Allow this Agent to manage projects on this host.
  --read-only          Limit the Agent to resource and port checks (default for new nodes).
  --backup-root PATH --backup-key-file PATH   Dedicated runtime repository and key.
  --runtime-profile compact|upstream
                       Select the project resource profile (default compact).
  --nginx-token-file PATH
                       Enable managed TLS with a dedicated Nginx Agent token file.
                       Use an absolute path to one private token, never a Manager .env.
  --help-native-ha     Show optional three-seat Patroni commands and flags.
  --help               Show this message.

Use a dedicated Linux host with Docker Engine and a private IP assigned to the host.
Start and join inherit omitted settings from the existing Agent container.
Repeat custom settings after stop removes the container. Keep the invitation out of argv.
HELP
}
native_ha_usage() {
  cat <<'HELP'
Native three-seat HA compatibility (separate from K3s V3)
Usage: sudo ./scripts/install-supabase-node.sh ACTION [options]

  workloads install|check|stop|status singleton|realtime|both
                       Manage optional HA systemd services after Agent enrollment.
                       Reads /etc/supabase/ha-singleton.conf and/or realtime.json.
                       Stop these services before removing the Agent.
  prepare-next-term --ha-handoff PATH [--ha-standbys PATH] [--ha-output-dir PATH]
                       Ask the running replica Agent to verify one archived signed grant
                       (0600) and prepare the next enrollment without changing services.
                       Print JSON to stdout or create a new private directory containing
                       writer-ingress.json and takeover.json. On an independent controller,
                       supply --ha-standbys with two new standby registrations in a
                       private JSON array to generate takeover.json only. Requires Python 3.
  activate-next-term --ha-handoff PATH --ha-proposal-dir PATH --confirm-writer-recovered
                       Recheck the proposed files on the running Agent and preflight
                       before restarting. Use only after the new writer is confirmed.

Additional options for join and start:
  --ha-seed-image ID   Enable offline PostgreSQL initialization on A (local sha256 ID or off).
  --ha-primary-image ID   Enable Patroni on A (local sha256 ID or off, requires seed and etcd).
  --ha-standby-image ID Enable standby cloning on B/C and root key transfer on A (local Patroni sha256 ID or off).
  --ha-writer-ingress on|off
                       Experimental local writer listener (default off). Requires standby support.
                       Prestage writer-ingress.json (0600) in the private sibling directory
                       STATE_DIR-writer (0700). Preserve this directory across restarts.
                       Never use the same port as an Envoy writer proxy.
  --ha-confirm-writer PATH|recovered
                       recovered derives the configuration from the running
                       Agent after checking the exact lease and both replicas.
                       On start only, pin a recovered leader using local ready
                       configuration and its exact accepted handoff. Disables
                       takeover on this node. Verify all members before use.
  --ha-writer-grant-dir PATH
                       Enable signed standby ingress using a dedicated 0700 directory.
                       Supply 0600 writer-ingress.json (standby ready request and previous
                       leader), grant-key.pub (standard Base64 raw Ed25519 public key),
                       grant-port, grant-client.crt, grant-client-ca.crt, grant-server.crt
                       and grant-server.key. Requires Python 3 and OpenSSL. The installer
                       derives the client fingerprint and mounts TLS files read-only.
                       Requires a fresh or matching writer journal. Disable with
                       --ha-writer-ingress off. Preserve both directories across restarts.
  --ha-takeover-dir PATH|off
                       Run the experimental takeover controller or replica sampler
                       with a runtime Agent. Supply a dedicated 0700 directory with
                       takeover.json and private TLS files (0600). Requires Python 3.
                       dcsHosts maps dcs-a, dcs-b, dcs-c to distinct private IPv4s.
                       Local replica sampling also requires standby and etcd images.
                       Omit to inherit, use off to disable. Default off on new nodes.
  --ha-writer-gates LIST|off
                       Route Envoy only through the three installed writer gates.
                       LIST is A,B,C private IPv4:port values separated by commas.
                       Requires writer image and local ingress. Stop existing
                       proxies before changing routes. Omit to inherit.
  --ha-writer-image ID  Enable private Envoy proxies (local sha256 ID or off). Requires standby support.
                        Set on all three Agents before starting Patroni to allow private TLS connections
                        as authenticator. Stop proxies before disabling. Restart databases to revoke access.
  --ha-read-replicas on|off  Allow explicitly eventual REST reads on healthy standbys. Requires --ha-apps on.
  --ha-app-logs on|off  Retain local Docker logs for new private apps (2 x 1 MiB per replica). May contain sensitive data. Default off.
  --ha-apps on|off     Enable private PostgREST, Edge Functions and Envoy. New function deployments require a signed project JWT. Use trusted code only. Requires writer support.
                       Stop all replicas before disabling. No business functions are deployed.
  --ha-singleton-gates IP_A,IP_B,IP_C,SQL_PORT,S3_PORT,LIMIT|off
                       Reserve local SQL and S3 slots for one task IP per seat. Requires --ha-s3-gate.
                       Launch the task through scripts/run-ha-singleton.py on its local Agent host.
  --ha-s3-gate PORT,UPSTREAM,LB_IP,LIMIT|off
                       Gate a private S3 TLS stream on the writer address.
                       UPSTREAM is a private IPv4:port. Only the trusted L4
                       balancer LB_IP can connect. Requires --ha-writer-gates.
  --ha-storage-env-file PATH|off
                       Use a dedicated 0600 Docker env file with --ha-apps on.
                       Set HA_STORAGE_S3_ENDPOINT (HTTPS), HA_STORAGE_S3_BUCKET,
                       HA_STORAGE_S3_REGION, HA_STORAGE_S3_ACCESS_KEY_ID and
                       HA_STORAGE_S3_SECRET_ACCESS_KEY. HA_STORAGE_S3_CA_FILE is an
                       optional absolute host path to a public PEM CA certificate.
                       Do not use the Manager environment file. Stop Storage before disabling.
  --ha-etcd-image ID   Enable etcd on a runtime Agent using a local sha256 image ID.
                       Use "off" to disable new starts after stopping etcd.
HELP
}

die() { printf 'error: %s\n' "$*" >&2; exit 1; }

case "${1:-}" in
  --help-native-ha) native_ha_usage; exit 0 ;;
  --help|-h) usage; exit 0 ;;
  k3s)
    shift
    dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/k3s" && pwd)
    case "${1:-}" in
      init|join-server|join-agent) exec /bin/bash "$dir/bootstrap.sh" "$@" ;;
      pack|verify) exec /usr/bin/python3 -I -B "$dir/bundle.py" "$@" ;;
      render) exec /usr/bin/python3 -I -B "$dir/workloads.py" "$@" ;;
      dashboard) shift; exec /usr/bin/python3 -I -B "$dir/dashboard.py" "$@" ;;
      database) shift; exec /usr/bin/python3 -I -B "$dir/database.py" "$@" ;;
      aliyun-console) shift; exec python3 -I -B "$dir/aliyun_console.py" "$@" ;;
      aliyun) shift; exec python3 -I -B "$dir/aliyun_auto.py" "$@" ;;
      standard) shift; exec /usr/bin/python3 -I -B "$dir/standard_install.py" "$@" ;;
      deploy-ha) shift; exec /usr/bin/python3 -I -B "$dir/standard_deploy.py" "$@" ;;
      v3) shift; exec /usr/bin/python3 -I -B "$dir/v3.py" "$@" ;;
      elastic) shift; exec /usr/bin/python3 -I -B "$dir/elastic.py" "$@" ;;
      cores) shift; exec /usr/bin/python3 -I -B "$dir/cores.py" "$@" ;;
      core-postgres) shift; exec /usr/bin/python3 -I -B "$dir/core_pg.py" "$@" ;;
      social-gateway) shift; exec /usr/bin/python3 -I -B "$dir/social_gateway.py" "$@" ;;
      social-resize) shift; exec /usr/bin/python3 -I -B "$dir/social_resize.py" "$@" ;;
      core-shrink) shift; exec /usr/bin/python3 -I -B "$dir/core_shrink.py" "$@" ;;
      core-failover) shift; exec /usr/bin/python3 -I -B "$dir/core_failover.py" "$@" ;;
      ess-identity) shift; exec /usr/bin/python3 -I -B "$dir/ess_identity.py" "$@" ;;
      v3-ess-cycle) shift; exec /usr/bin/python3 -I -B "$dir/v3_ess_cycle.py" "$@" ;;
      ess-cycle) shift; exec /usr/bin/python3 -I -B "$dir/ess_cycle.py" "$@" ;;
      compute) shift; exec /usr/bin/python3 -I -B "$dir/compute.py" "$@" ;;
      keda) shift; exec /usr/bin/python3 -I -B "$dir/keda.py" "$@" ;;
      autoscale) shift; exec /usr/bin/python3 -I -B "$dir/autoscale.py" "$@" ;;
      evolve) shift; exec /usr/bin/python3 -I -B "$dir/evolve.py" "$@" ;;
      migrate) shift; exec /usr/bin/python3 -I -B "$dir/migration.py" "$@" ;;
      deploy|rollback) exec /usr/bin/python3 -I -B "$dir/release.py" "$@" ;;
      -h|--help) echo 'k3s standard|deploy-ha|pack|verify|init|join-server|join-agent|render|deploy|rollback|evolve|migrate|keda|autoscale|elastic|v3|aliyun|aliyun-console|compute|ess-identity|ess-cycle|cores|core-postgres|core-failover|core-shrink|social-gateway|social-resize|database|dashboard [options] (see docs/operations/k3s.md)' ;;
      *) die 'unknown K3s action; use k3s --help' ;;
    esac
    exit 0 ;;
  workloads) shift; exec /usr/bin/python3 -I -B "$(dirname "${BASH_SOURCE[0]}")/install-ha-workloads.py" "$@" ;;
  prepare|prepare-next-term|activate-next-term|join|start|stop) action=$1; shift ;;
  *) usage >&2; exit 1 ;;
esac

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
state=/var/lib/supabase-manager-node
root=
backup_root='' backup_key=''
name=supabase-manager-node
owner=org.supabase-manager.node-state
default_image=supabase-manager-node:local
image='' mode='' profile='' nginx_file='' etcd_image='' seed_image='' primary_image='' standby_image='' writer_image='' writer_gates='' s3_gate='' singleton_gates='' writer_ingress='' grant_dir='' grant_stage='' grant_update='' confirm_writer='' ha_apps='' ha_app_logs='' ha_read_replicas=''
id='' address='' manager='' ca='' storage_file='' storage_ca='' takeover_dir=''
handoff='' output_dir='' standbys='' proposal_dir='' confirmed='' term_stage=''
while (($#)); do
  if [[ "$action" == activate-next-term ]]; then
    case "$1" in
      --state-dir|--ha-handoff|--ha-proposal-dir) ;;
      --confirm-writer-recovered) [[ -z "$confirmed" ]] || die "duplicate confirmation"; confirmed=yes; shift; continue ;;
      *) die "unsupported activation option" ;;
    esac
  elif [[ "$action" == prepare-next-term ]]; then
    case "$1" in
      --state-dir|--ha-handoff|--ha-output-dir|--ha-standbys) ;;
      *) die "unsupported option for prepare-next-term" ;;
    esac
  fi
  case "$1" in
    --runtime|--read-only)
      [[ -z "$mode" ]] || die "specify only one of --runtime and --read-only"
      mode=${1#--}
      shift
      continue
      ;;
  esac
  [[ $# -gt 1 && -n "$2" && "$2" != --* ]] || die "missing option value"
  case "$1" in
    --state-dir) state=$2 ;;
    --ha-standbys) [[ "$action" == prepare-next-term && -z "$standbys" ]] || die "unexpected or duplicate --ha-standbys"; standbys=$2 ;;
    --ha-proposal-dir) [[ "$action" == activate-next-term && -z "$proposal_dir" ]] || die "unexpected or duplicate proposal"; proposal_dir=$2 ;;
    --ha-handoff) [[ ( "$action" == prepare-next-term || "$action" == activate-next-term ) && -z "$handoff" ]] || die "unexpected or duplicate --ha-handoff"; handoff=$2 ;;
    --ha-output-dir) [[ "$action" == prepare-next-term && -z "$output_dir" ]] || die "unexpected or duplicate --ha-output-dir"; output_dir=$2 ;;
    --backup-root) [[ -z "$backup_root" ]] || die "duplicate backup root"; backup_root=$2 ;;
    --backup-key-file) [[ -z "$backup_key" ]] || die "duplicate backup key"; backup_key=$2 ;;
    --project-root) root=$2 ;;
    --image) image=$2 ;;
    --ha-seed-image) [[ -z "$seed_image" ]] || die "duplicate --ha-seed-image"; seed_image=$2 ;;
    --ha-primary-image) [[ -z "$primary_image" ]] || die "duplicate --ha-primary-image"; primary_image=$2 ;;
    --ha-standby-image) [[ -z "$standby_image" ]] || die "duplicate --ha-standby-image"; standby_image=$2 ;;
    --ha-app-logs) [[ -z "$ha_app_logs" ]] || die "duplicate --ha-app-logs"; ha_app_logs=$2 ;;
    --ha-storage-env-file) [[ -z "$storage_file" ]] || die "duplicate --ha-storage-env-file"; storage_file=$2 ;;
    --ha-read-replicas) [[ -z "$ha_read_replicas" ]] || die "duplicate --ha-read-replicas"; ha_read_replicas=$2 ;;
    --ha-apps) [[ -z "$ha_apps" ]] || die "duplicate --ha-apps"; ha_apps=$2 ;;
    --ha-writer-ingress) [[ -z "$writer_ingress" ]] || die "duplicate --ha-writer-ingress"; writer_ingress=$2 ;;
    --ha-confirm-writer) [[ -z "$confirm_writer" ]] || die "duplicate --ha-confirm-writer"; confirm_writer=$2 ;;
    --ha-writer-grant-dir) [[ -z "$grant_dir" ]] || die "duplicate --ha-writer-grant-dir"; grant_dir=$2 ;;
    --ha-takeover-dir) [[ -z "$takeover_dir" ]] || die "duplicate --ha-takeover-dir"; takeover_dir=$2 ;;
    --ha-singleton-gates) [[ -z "$singleton_gates" && -n "$2" ]] || die "invalid or duplicate singleton gates"; singleton_gates=$2 ;;
    --ha-s3-gate) [[ -z "$s3_gate" && -n "$2" ]] || die "invalid or duplicate S3 gate"; s3_gate=$2 ;;
    --ha-writer-gates) [[ -z "$writer_gates" && -n "$2" ]] || die "invalid or duplicate writer gates"; writer_gates=$2 ;;
    --ha-writer-image) [[ -z "$writer_image" ]] || die "duplicate --ha-writer-image"; writer_image=$2 ;;
    --ha-etcd-image) [[ -z "$etcd_image" ]] || die "duplicate --ha-etcd-image"; etcd_image=$2 ;;
    --runtime-profile) profile=$2 ;;
    --nginx-token-file) [[ -z "$nginx_file" ]] || die "duplicate --nginx-token-file"; nginx_file=$2 ;;
    --id) id=$2 ;;
    --address) address=$2 ;;
    --manager) manager=$2 ;;
    --ca-file) ca=$2 ;;
    *) die "unknown option" ;;
  esac
  shift 2
done

check_path() {
  local path=$1 part=$1
  [[ "$path" == /* && "$path" != */ && "$path" != *//* && "$path" != *:* && "$path" != *,* &&
    "$path/" != */../* && "$path/" != */./* && "$path" != *[[:cntrl:]]* ]] || die "expected a clean absolute path"
  # Checking the final directory alone would allow a symlinked parent to
  # redirect an apparently dedicated project mount into Agent state.
  while [[ -n "$part" ]]; do
    [[ ! -L "$part" ]] || die "symlinks are not allowed in mount paths"
    part=${part%/*}
  done
}

if [[ -n "$backup_root$backup_key" ]]; then
  [[ ( "$action" == start || "$action" == join ) && -n "$backup_root" && -n "$backup_key" ]] ||
    die "supply both backup paths for a runtime Agent"
fi

check_root() {
  check_path "$1"
  [[ "$1/" != "$state/"* && "$state/" != "$1/"* ]] || die "project root and Agent state must be separate"
  case "$1" in
    /home|/mnt|/opt|/srv|/tmp|/var|/var/lib) die "choose a dedicated project directory" ;;
  esac
  local protected
  for protected in /bin /boot /dev /etc /lib /lib64 /proc /root /run /sbin /sys /usr \
    /var/lib/docker /var/lib/containerd /var/lib/kubelet /var/run /var/log /node /node-nginx-token; do
    [[ "$1/" != "$protected/"* ]] || die "choose a dedicated project directory outside system paths"
  done
}

check_image() {
  [[ "$1" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$ ]] || die "invalid image"
}

check_nginx_file() {
  check_path "$nginx_file"
  [[ -f "$nginx_file" && -r "$nginx_file" && "$nginx_file" != */.env && "$nginx_file" != *.env &&
    "$nginx_file" != "$root/"* && "$nginx_file" != "$state/"* ]] || die "use a dedicated Nginx token file outside project and Agent directories"
  # Validate without copying the token into a shell variable, arguments,
  # environment, Docker labels or diagnostics.
  LC_ALL=C awk '
    NR != 1 || length < 32 || length > 4096 || /[[:space:][:cntrl:]]/ || /=.*[^=]/ || /replace-with/ { exit 1 }
    END { if (NR != 1) exit 1 }
  ' "$nginx_file" || die "expected one Nginx token of at least 32 bytes"
}

check_storage_file() {
  check_path "$storage_file"
  [[ -f "$storage_file" && -r "$storage_file" && "$storage_file" != "$root/"* &&
     "$storage_file" != "$state/"* && "$storage_file" != "${state}-writer/"* ]] ||
    die "use a dedicated Storage env file outside project and Agent directories"
  local perms
  perms=$(stat -c '%a' "$storage_file" 2>/dev/null || stat -f '%Lp' "$storage_file")
  [[ "$perms" == 600 || "$perms" == 400 ]] || die "Storage env file requires mode 0600 or 0400"
  # Do not source the file or expose its credentials in argv, labels or diagnostics.
  # Only the optional CA path is returned to the shell.
  storage_ca=$(LC_ALL=C awk '
    !NF || /^#/ { next }
    !/^HA_STORAGE_S3_(ENDPOINT|BUCKET|REGION|ACCESS_KEY_ID|SECRET_ACCESS_KEY|CA_FILE)=/ { exit 1 }
    {
      key = substr($0, 1, index($0, "=")-1)
      value = substr($0, index($0, "=")+1)
      if (seen[key]++ || value !~ /^[!-~]+$/ || length(value)>512) exit 1
      if (key=="HA_STORAGE_S3_CA_FILE") ca=value
      else count++
      if (key=="HA_STORAGE_S3_ENDPOINT" && value !~ /^https:\/\/[a-z0-9.-]+(:[0-9]+)?$/) exit 1
    }
    END { if (count!=5) exit 1; if (ca!="") print ca }
  ' "$storage_file") || die "expected only HA Storage S3 settings in the dedicated env file"
  if [[ -n "$storage_ca" ]]; then
    check_path "$storage_ca"
    [[ -f "$storage_ca" && -r "$storage_ca" && "$storage_ca" != "$root/"* && "$storage_ca" != "$state/"* &&
       "$storage_ca" != "${state}-writer/"* && "$storage_ca" != *\"* && "$storage_ca" != /node/* &&
       "$storage_ca" != /run/* && "$storage_ca" != /var/run/* && "$storage_ca" != /node-writer/* ]] ||
      die "expected a separate public Storage CA file"
    ! grep -q 'PRIVATE KEY' "$storage_ca" && openssl x509 -in "$storage_ca" -noout >/dev/null 2>&1 ||
      die "expected a PEM Storage CA without private keys"
  fi
}

cleanup_grant_stage() {
  if [[ -n "$term_stage" ]]; then
    # Only the private directory created by this invocation, before cutover.
    python3 -I -c 'import shutil,sys; shutil.rmtree(sys.argv[1])' "$term_stage"
  fi
  if [[ -n "$grant_update" && -f "$grant_update" ]]; then unlink "$grant_update"; fi
  if [[ -n "$grant_stage" ]]; then
    for file in writer-ingress.json grant-server.crt grant-server.key grant-client-ca.crt; do
      if [[ -f "$grant_stage/$file" ]]; then unlink "$grant_stage/$file"; fi
    done
    rmdir "$grant_stage"
  fi
}

prepare_grants() {
  check_path "$grant_dir"
  local path
  for path in "$root" "$state" "$writer_dir"; do
    [[ "$grant_dir/" != "$path/"* && "$path/" != "$grant_dir/"* ]] ||
      die "grant credentials require a dedicated directory"
  done
  [[ "$nginx_file" != "$grant_dir/"* && "$ca" != "$grant_dir/"* && "$storage_file" != "$grant_dir/"* ]] ||
    die "grant credentials cannot be used by other services"
  if [[ ! -e "$writer_dir" ]]; then
    grant_stage=$(mktemp -d "$writer_dir.stage.XXXXXXXX")
    trap cleanup_grant_stage EXIT
    writer_check_dir=$grant_stage
  else
    grant_update=$(mktemp "$writer_dir/.next-grant.XXXXXXXX")
    trap cleanup_grant_stage EXIT
  fi
  # Use the pinned Agent's read-only preflight for the full request contract.
  # Only the three transport fields are derived here. The private key never
  # enters JSON, environment settings or the persistent writer journal.
  python3 -I - "$grant_dir" "$writer_check_dir" "$grant_stage" "$grant_update" <<'PY' || die "invalid grant bundle or mismatched writer history"
import base64, hashlib, json, os, re, ssl, stat, sys
from pathlib import Path

source, target = map(Path, sys.argv[1:3])

def require(ok):
    if not ok:
        raise ValueError()

def private(path, directory=False):
    st = path.lstat()
    expected = stat.S_IFDIR | 0o700 if directory else stat.S_IFREG | 0o600
    require(st.st_uid == os.geteuid() and st.st_mode == expected)
    require(directory or (st.st_nlink == 1 and st.st_size <= 16384))

def unique(entries):
    obj = dict(entries)
    require(len(obj) == len(entries))
    return obj

try:
    private(source, True)
    private(target, True)
    tls = ("grant-server.crt", "grant-server.key", "grant-client-ca.crt")
    for name in tls + ("grant-client.crt", "grant-port", "grant-key.pub", "writer-ingress.json"):
        private(source / name)
    for name in ("grant-client.crt", "grant-server.crt", "grant-client-ca.crt"):
        require(b"PRIVATE KEY" not in (source / name).read_bytes())
    public = (source / "grant-key.pub").read_bytes().strip()
    decoded = base64.b64decode(public, validate=True)
    require(len(decoded) == 32 and any(decoded) and base64.b64encode(decoded) == public)
    port = (source / "grant-port").read_bytes().strip()
    require(re.fullmatch(rb"[1-9][0-9]{3,4}", port) and 1024 <= int(port) <= 65535 and int(port) != 5432)
    leaf = ssl.PEM_cert_to_DER_cert((source / "grant-client.crt").read_text("ascii").strip())
    cfg = json.loads((source / "writer-ingress.json").read_bytes(), object_pairs_hook=unique)
    require(isinstance(cfg, dict) and not {"grantKey", "grantPort", "grantClientSHA256", "handoff"}.intersection(cfg))
    cfg.update(grantKey=public.decode("ascii"), grantPort=int(port), grantClientSHA256=hashlib.sha256(leaf).hexdigest())
    raw = json.dumps(cfg, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()
    require(len(raw) <= 16384)
    config = target / "writer-ingress.json"
    if sys.argv[3]:
        with config.open("xb") as out:
            out.write(raw)
        # Empty mount points allow nesting read-only binds during preflight.
        for name in tls:
            (target / name).touch(mode=0o600, exist_ok=False)
    else:
        private(config)
        changed = config.read_bytes() != raw
        if changed:
            require(isinstance(cfg.get("grantHistory"), list) and cfg["grantHistory"])
            private(Path(sys.argv[4]))
            with open(sys.argv[4], "wb") as out:
                out.write(raw)
                out.flush()
                os.fsync(out.fileno())
        for name in tls:
            if changed and not (target / name).exists():
                (target / name).touch(mode=0o600, exist_ok=False)
            private(target / name)
            require((target / name).stat().st_size == 0)
except Exception:
    sys.exit(1)
PY
  openssl verify -purpose sslclient -CAfile "$grant_dir/grant-client-ca.crt" "$grant_dir/grant-client.crt" >/dev/null 2>&1 ||
    die "invalid grant client certificate"
}

prepare_takeover() {
  check_path "$takeover_dir"
  local path
  for path in "$root" "$state" "${state}-writer" "$grant_dir"; do
    [[ -z "$path" ]] && continue
    [[ "$takeover_dir/" != "$path/"* && "$path/" != "$takeover_dir/"* ]] ||
      die "takeover credentials require a dedicated directory"
  done
  for path in "$nginx_file" "$ca" "$storage_file" "$storage_ca"; do
    [[ "$path" != "$takeover_dir/"* ]] || die "takeover credentials cannot be used by other services"
  done
  [[ "$root/" != /node-takeover/* && "$storage_ca/" != /node-takeover/* ]] ||
    die "takeover mount conflicts with another mount"

  # The Agent performs full schema, identity and certificate checks offline.
  # Export only canonical IP literals to the Docker CLI. Never source the file.
  local addresses
  addresses=$(python3 -I - "$takeover_dir" "${standby_image:+standby}" <<'PY'
import ipaddress, json, os, stat, sys
from pathlib import Path

def require(ok):
    if not ok:
        raise ValueError()

def unique(items):
    obj = dict(items)
    require(len(obj) == len(items))
    return obj

try:
    root = Path(sys.argv[1])
    st = root.lstat()
    require(st.st_uid == os.geteuid() and st.st_mode == (stat.S_IFDIR | 0o700))
    for child in root.iterdir():
        st = child.lstat()
        require(st.st_uid == os.geteuid() and st.st_mode == (stat.S_IFREG | 0o600) and st.st_nlink == 1)
    cfg = root / "takeover.json"
    require(cfg.stat().st_size <= 1 << 20)
    spec = json.loads(cfg.read_bytes(), object_pairs_hook=unique)
    require(spec["role"] in ("controller", "replica", "replacement"))
    if spec["role"] == "replacement":
        require(sys.argv[2] == "standby" and isinstance(spec["replacement"], dict))
    if spec["role"] == "replica" or spec.get("replica") is not None:
        require(sys.argv[2] == "standby" and isinstance(spec["replica"], dict))
    hosts = spec["dcsHosts"]
    names = ("dcs-a", "dcs-b", "dcs-c")
    require(isinstance(hosts, dict) and set(hosts) == set(names))
    networks = tuple(map(ipaddress.ip_network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))
    values = [hosts[name] for name in names]
    require(len(set(values)) == 3)
    for value in values:
        address = ipaddress.IPv4Address(value)
        require(str(address) == value and any(address in net for net in networks))
    print(*values)
except Exception:
    sys.exit(1)
PY
  ) || die "invalid takeover directory, dcsHosts or missing standby support"
  read -r dcs_a dcs_b dcs_c <<<"$addresses"
}

if [[ -n "$confirm_writer" ]]; then
  [[ "$action" == start && "$mode" == runtime && -z "$grant_dir" && "${writer_ingress:-on}" == on && "${takeover_dir:-off}" == off ]] || die "confirm requires start --runtime without grants or takeover"
  if [[ "$confirm_writer" != recovered ]]; then check_path "$confirm_writer"; fi
  writer_ingress=on
  takeover_dir=off
fi
check_path "$state"
if [[ -n "$root" ]]; then check_root "$root"; fi
if [[ -n "$image" ]]; then check_image "$image"; fi
if [[ "$action" == prepare || "$action" == stop ]]; then
  [[ -z "$mode$profile$nginx_file$etcd_image$seed_image$primary_image$standby_image$writer_image$writer_gates$s3_gate$singleton_gates$writer_ingress$grant_dir$ha_apps$ha_app_logs$ha_read_replicas$storage_file$takeover_dir" ]] || die "runtime settings apply to join and start only"
fi
if [[ -n "$profile" ]]; then
  [[ "$profile" == compact || "$profile" == upstream ]] || die "invalid runtime profile"
fi
if [[ -n "$nginx_file" ]]; then check_path "$nginx_file"; fi
case "$action" in
  activate-next-term)
    [[ -n "$handoff" && -n "$proposal_dir" && "$confirmed" == yes ]] || die "activation requires handoff, proposal directory and confirmed writer recovery"
    check_path "$handoff"
    check_path "$proposal_dir"
    ;;
  prepare-next-term)
    [[ -n "$handoff" ]] || die "prepare-next-term requires --ha-handoff"
    check_path "$handoff"
    if [[ -n "$standbys" ]]; then check_path "$standbys"; fi
    if [[ -n "$output_dir" ]]; then
      check_path "$output_dir"
      [[ ! -e "$output_dir" ]] || die "use a new output directory"
    fi
    ;;
  prepare) [[ "$id" =~ ^[a-z0-9][a-z0-9_-]{0,62}$ && "$id" != local && -n "$address" ]] || die "prepare requires --id and --address" ;;
  join)
    [[ "$manager" =~ ^https://[^/@?#[:space:]]+/?$ ]] || die "join requires a Manager HTTPS origin"
    if [[ -n "$ca" ]]; then check_path "$ca"; [[ -f "$ca" ]] || die "missing CA file"; fi
    ;;
esac
command -v docker >/dev/null || die "Docker Engine is required"
# Never send mounts or credentials to a remote Docker context.
export DOCKER_HOST=unix:///var/run/docker.sock
unset DOCKER_CONTEXT
docker info --format '{{.OSType}}' | grep -qx linux || die "a local Linux Docker Engine is required"

common=(--read-only --cap-drop ALL --security-opt no-new-privileges:true
  -e PROVISIONER_MODE=node -e NODE_STATE_DIR=/node)
if [[ "$action" == prepare ]]; then
  mkdir -p "$state"
  if [[ -z "$image" ]]; then
    image=$default_image
    docker build -f "$repo/deploy/Dockerfile.provisioner" -t "$image" "$repo" >&2
  fi
  exec docker run --rm --network none "${common[@]}" -v "$state:/node" \
    -e NODE_ACTION=prepare -e "NODE_ID=$id" -e "NODE_ADDRESS=$address" "$image"
fi

[[ -d "$state" ]] || die "prepare the node first"
existing=$(docker container ls -aq --no-trunc --filter "name=^/${name}$")
if [[ -n "$existing" ]]; then
  label=$(docker container inspect --format "{{index .Config.Labels \"$owner\"}}" "$existing")
  [[ "$label" == "$state" ]] || die "existing container belongs to another installation"
fi

stop_owned() {
  if [[ -n "$existing" ]]; then
    docker container stop "$existing" >/dev/null
    docker container rm "$existing" >/dev/null
  fi
}
if [[ "$action" == stop ]]; then stop_owned; exit 0; fi

saved_label() {
  local value
  value=$(docker container inspect --format "{{index .Config.Labels \"org.supabase-manager.$1\"}}" "$existing") || die "cannot inspect Agent settings"
  if [[ "$value" != "<no value>" ]]; then printf '%s' "$value"; fi
}

if [[ "$action" == prepare-next-term ]]; then
  [[ -n "$existing" && "$(saved_label node-mode)" == runtime &&
     "$(docker container inspect --format '{{.State.Status}}:{{.RestartCount}}' "$existing")" == running:* ]] ||
    die "a running runtime Agent is required"
  if [[ -n "$output_dir" ]]; then
    for active in "$state" "${state}-writer" "$(saved_label project-root)" "$(saved_label ha-writer-grant-dir)" "$(saved_label ha-takeover-dir)"; do
      [[ -z "$active" || "$output_dir/" != "$active/"* ]] || die "keep proposals outside active Agent directories"
    done
  fi
  # Keep the signed bytes off argv and pin each parent directory while opening
  # files. Only a complete response from a successful exec may be published.
  python3 -I - "$existing" "$handoff" "$output_dir" "$standbys" <<'PY' || die "next-term proposal unavailable"
import json, os, stat, subprocess, sys

def require(ok):
    if not ok:
        raise ValueError()

def parent(path):
    dirs = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    fd = os.open("/", dirs)
    for part in os.path.dirname(path).split("/")[1:]:
        if part:
            child = os.open(part, dirs, dir_fd=fd)
            os.close(fd)
            fd = child
    return fd, os.path.basename(path)

def unique(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs))
    return obj

def read_private(source, limit):
    fd, name = parent(source)
    try:
        grant = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
    finally:
        os.close(fd)
    with os.fdopen(grant, "rb") as f:
        st = os.fstat(f.fileno())
        require(st.st_mode == stat.S_IFREG | 0o600 and st.st_uid == os.geteuid())
        require(st.st_nlink == 1 and 0 < st.st_size <= limit)
        raw = f.read(limit+1)
        require(len(raw) == st.st_size)
        return raw

try:
    agent, source, output, standbys = sys.argv[1:]
    raw = read_private(source, 16384)
    signed = json.loads(raw, object_pairs_hook=unique)
    require(isinstance(signed["Proof"], dict) and isinstance(signed["Signature"], str))
    command = "prepare-next-term"
    outputs = {"takeover": ("takeover.json", 65536)}
    if standbys:
        command = "prepare-next-controller"
        peers = json.loads(read_private(standbys, 65536), object_pairs_hook=unique)
        require(isinstance(peers, list) and len(peers) == 2 and all(isinstance(p, dict) for p in peers))
        raw = json.dumps({"handoff":signed, "standbys":peers}, separators=(",", ":"), allow_nan=False).encode()
    else:
        outputs["writer"] = ("writer-ingress.json", 16384)
    response = subprocess.run(["docker", "exec", "-i", "-e", "NODE_ACTION="+command,
                               agent, "/usr/local/bin/provisioner", command],
                              input=raw, stdout=subprocess.PIPE, check=True).stdout
    proposal = json.loads(response, object_pairs_hook=unique)
    require(set(proposal) == set(outputs))
    if standbys:
        require(proposal["takeover"]["role"] == "controller" and "replica" not in proposal["takeover"])
    else:
        require(not {"grantKey", "grantPort", "grantClientSHA256", "handoff"}.intersection(proposal["writer"]))
    files = {}
    for key, (name, limit) in outputs.items():
        require(isinstance(proposal[key], dict) and proposal[key])
        files[name] = json.dumps(proposal[key], separators=(",", ":"), allow_nan=False).encode()
        require(len(files[name]) <= limit)
    if not output:
        sys.stdout.buffer.write(response)
    else:
        fd, name = parent(output)
        os.mkdir(name, 0o700, dir_fd=fd)
        target = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
        st = os.fstat(target)
        require(st.st_uid == os.geteuid() and st.st_mode == stat.S_IFDIR | 0o700)
        created = []
        try:
            for filename, data in files.items():
                file = os.open(filename, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=target)
                created.append(filename)
                with os.fdopen(file, "wb") as out:
                    out.write(data)
        except Exception:
            for filename in created:
                os.unlink(filename, dir_fd=target)
            os.rmdir(name, dir_fd=fd)
            raise
except Exception:
    sys.exit(1)
PY
  exit 0
fi

previous_mode=read-only
if [[ -n "$existing" ]]; then
  previous_mode=$(saved_label node-mode)
  previous_mode=${previous_mode:-read-only}
  [[ "$previous_mode" == runtime || "$previous_mode" == read-only ]] || die "invalid saved Agent mode"
  previous_root=$(saved_label project-root)
  if [[ "$previous_mode" == runtime || "$mode" == runtime ]]; then
    [[ -n "$previous_root" && ( -z "$root" || "$root" == "$previous_root" ) ]] || die "cannot change the project root of a runtime Agent"
  fi
  root=${root:-$previous_root}
  if [[ -z "$image" ]]; then
    image=$(saved_label node-image)
    if [[ -z "$image" ]]; then
      image=$(docker container inspect --format '{{.Config.Image}}' "$existing")
      check_image "$image"
    fi
  fi
  if [[ "${mode:-$previous_mode}" == runtime ]]; then
    saved_backup_root=$(saved_label backup-root)
    saved_backup_key=$(saved_label backup-key-file)
    if [[ -n "$saved_backup_root$saved_backup_key" ]]; then
      [[ -n "$saved_backup_root" && -n "$saved_backup_key" &&
         "${backup_root:-$saved_backup_root}" == "$saved_backup_root" &&
         "${backup_key:-$saved_backup_key}" == "$saved_backup_key" ]] || die "cannot replace the saved backup repository or key"
      backup_root=$saved_backup_root
      backup_key=$saved_backup_key
    fi
    if [[ -z "$seed_image" ]]; then seed_image=$(saved_label ha-seed-image); fi
    if [[ -z "$primary_image" ]]; then primary_image=$(saved_label ha-primary-image); fi
    if [[ -z "$standby_image" ]]; then standby_image=$(saved_label ha-standby-image); fi
    if [[ -z "$ha_read_replicas" && "$ha_apps" != off ]]; then ha_read_replicas=$(saved_label ha-read-replicas); fi
    if [[ -z "$ha_app_logs" && "$ha_apps" != off ]]; then ha_app_logs=$(saved_label ha-app-logs); fi
    if [[ -z "$ha_apps" ]]; then ha_apps=$(saved_label ha-apps); fi
    if [[ -z "$storage_file" && "$ha_apps" == on ]]; then storage_file=$(saved_label ha-storage-env-file); fi
    if [[ -z "$writer_ingress" && -z "$grant_dir" ]]; then writer_ingress=$(saved_label ha-writer-ingress); fi
    if [[ "$writer_ingress" != off && -z "$grant_dir$confirm_writer" ]]; then grant_dir=$(saved_label ha-writer-grant-dir); fi
    if [[ -z "$takeover_dir" ]]; then takeover_dir=$(saved_label ha-takeover-dir); fi
    if [[ -z "$writer_image" ]]; then writer_image=$(saved_label ha-writer-image); fi
    if [[ -z "$singleton_gates" ]]; then singleton_gates=$(saved_label ha-singleton-gates); fi
    if [[ -z "$s3_gate" ]]; then s3_gate=$(saved_label ha-s3-gate); fi
    if [[ -z "$writer_gates" ]]; then writer_gates=$(saved_label ha-writer-gates); fi
    if [[ -z "$etcd_image" ]]; then etcd_image=$(saved_label ha-etcd-image); fi
    if [[ -z "$profile" ]]; then profile=$(saved_label runtime-profile); fi
    if [[ -z "$nginx_file" ]]; then nginx_file=$(saved_label nginx-token-file); fi
  fi
fi
mode=${mode:-$previous_mode}
image=${image:-$default_image}
root=${root:-/opt/supabase-manager/projects}
check_image "$image"
check_root "$root"
if [[ -n "$backup_root$backup_key" ]]; then
  [[ "$mode" == runtime ]] || die "backup paths require --runtime"
  check_root "$backup_root"
  check_path "$backup_key"
  [[ -d "$backup_root" && -f "$backup_key" && "$backup_key" != "$backup_root/"* &&
     "$backup_key" != "$state/"* && "$backup_root/" != "$root/"* && "$root/" != "$backup_root/"* &&
     "$backup_key" != "$root/"* && "$backup_key" != "$nginx_file" && "$backup_key" != "$storage_file" ]] ||
     die "use separate private backup, key, project and Agent paths"
  LC_ALL=C grep -Eq '^[[:xdigit:]]{64}$' "$backup_key" || die "invalid backup key file"
fi
if [[ "$action" == activate-next-term ]]; then
  [[ -n "$existing" && "$mode" == runtime && -n "$takeover_dir" &&
     "$(docker container inspect --format '{{.State.Status}}:{{.RestartCount}}' "$existing")" == running:* ]] ||
    die "a running enrolled Agent is required"
  check_path "$takeover_dir"
  if [[ -n "$grant_dir" ]]; then check_path "$grant_dir"; fi
  term_stage=$(mktemp -d "$state.term.XXXXXXXX")
  trap cleanup_grant_stage EXIT
  python3 -I - "$existing" "$handoff" "$proposal_dir" "$takeover_dir" "$grant_dir" "$term_stage" <<'PYTERM' || die "next-term activation rejected"
import json, os, stat, subprocess, sys
from pathlib import Path

def require(ok):
    if not ok:
        raise ValueError()

def private_dir(path):
    st = path.lstat()
    require(st.st_mode == stat.S_IFDIR | 0o700 and st.st_uid == os.geteuid())

def read(path, limit=65536):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as f:
        st = os.fstat(f.fileno())
        require(st.st_mode == stat.S_IFREG | 0o600 and st.st_uid == os.geteuid())
        require(st.st_nlink == 1 and 0 < st.st_size <= limit)
        raw = f.read(limit+1)
        require(len(raw) == st.st_size)
        return raw

def stage(source, dest, filename, raw, allowed=None):
    private_dir(source)
    dest.mkdir(mode=0o700)
    require((source / filename).is_file())
    for child in source.iterdir():
        if child.name == filename or (allowed is not None and child.name not in allowed):
            continue
        (dest / child.name).write_bytes(read(child))
    (dest / filename).write_bytes(raw)

try:
    agent, handoff, proposal, takeover, grant, output = sys.argv[1:]
    proposal, output = Path(proposal), Path(output)
    private_dir(proposal)
    private_dir(output)
    names = {"takeover.json"}
    if grant:
        names.add("writer-ingress.json")
    require({p.name for p in proposal.iterdir()} == names)
    doc = read(proposal / "takeover.json")
    parts = [b'"handoff":'+read(handoff,16384), b'"takeover":'+doc]
    if grant:
        writer = read(proposal / "writer-ingress.json",16384)
        parts.append(b'"writer":'+writer)
    # Strict decoding in the Agent rejects unknown and duplicate keys.
    for part in parts:
        json.loads(part.split(b":",1)[1].decode("utf-8"))
    result = subprocess.run(["docker","exec","-i","-e","NODE_ACTION=verify-next-term",agent,
                             "/usr/local/bin/provisioner","verify-next-term"],
                            input=b"{"+b",".join(parts)+b"}",stdout=subprocess.PIPE,check=True)
    require(result.stdout == b"ha-next-term-v1-ready\n")
    stage(Path(takeover),output/"takeover","takeover.json",doc)
    if grant:
        stage(Path(grant),output/"grant","writer-ingress.json",writer,
              {"grant-server.crt","grant-server.key","grant-client-ca.crt","grant-client.crt","grant-port","grant-key.pub"})
except Exception:
    sys.exit(1)
PYTERM
  takeover_dir="$term_stage/takeover"
  if [[ -n "$grant_dir" ]]; then grant_dir="$term_stage/grant"; fi
fi
if [[ "$mode" == runtime ]]; then
  if [[ "$seed_image" == off ]]; then seed_image=''; fi
  if [[ "$primary_image" == off ]]; then primary_image=''; fi
  if [[ "$standby_image" == off ]]; then standby_image=''; fi
  if [[ "$writer_image" == off ]]; then writer_image=''; fi
  if [[ "$etcd_image" == off ]]; then etcd_image=''; fi
  if [[ -n "$etcd_image" ]]; then
    [[ "$etcd_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "expected local etcd image ID"
    [[ "$(docker image inspect --format '{{.Id}}' "$etcd_image")" == "$etcd_image" ]] || die "local etcd image unavailable"
  fi
  if [[ -n "$seed_image" ]]; then
    [[ -n "$etcd_image" && "$seed_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "expected local seed image ID and enabled etcd"
    [[ "$(docker image inspect --format '{{.Id}}' "$seed_image")" == "$seed_image" ]] || die "local seed image unavailable"
  fi
  if [[ -n "$primary_image" ]]; then
    [[ -n "$seed_image" && "$primary_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "expected local primary image ID and enabled seed"
    [[ "$(docker image inspect --format '{{.Id}}' "$primary_image")" == "$primary_image" ]] || die "local primary image unavailable"
  fi
  if [[ -n "$standby_image" ]]; then
    [[ -n "$etcd_image" && "$standby_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "expected local standby image ID and enabled etcd"
    [[ -z "$primary_image" || "$primary_image" == "$standby_image" ]] || die "use the primary image for standby key transfer on A"
    [[ "$(docker image inspect --format '{{.Id}}' "$standby_image")" == "$standby_image" ]] || die "local standby image unavailable"
  fi
  if [[ -n "$writer_image" ]]; then
    [[ -n "$standby_image" && "$writer_image" =~ ^sha256:[0-9a-f]{64}$ ]] || die "expected local writer image ID and enabled standby support"
    [[ "$(docker image inspect --format '{{.Id}}' "$writer_image")" == "$writer_image" ]] || die "local writer image unavailable"
  fi
  if [[ -n "$grant_dir" ]]; then
    [[ "${writer_ingress:-on}" == on ]] || die "signed grants require writer ingress"
    writer_ingress=on
  fi
  case "${writer_ingress:-off}" in
    on)
      [[ -n "$standby_image" ]] || die "writer ingress requires standby support"
      writer_dir="${state}-writer"
      check_root "$writer_dir"
      [[ "$root/" != "$writer_dir/"* && "$writer_dir/" != "$root/"* && "$root/" != /node-writer/* &&
         "$nginx_file" != "$writer_dir/"* && "$ca" != "$writer_dir/"* ]] || die "use a separate writer directory"
      writer_check_dir=$writer_dir
      if [[ -n "$confirm_writer" ]]; then
        [[ -d "$writer_dir" && ! -L "$writer_dir/writer-ingress.json" ]] || die "missing writer state"
        grant_update=$(mktemp "$writer_dir/.next-grant.XXXXXXXX")
        trap cleanup_grant_stage EXIT
        if [[ "$confirm_writer" == recovered ]]; then
          [[ -n "$existing" ]] || die "a running Agent with an accepted grant is required"
          docker exec -e NODE_ACTION=prepare-confirmation "$existing" /usr/local/bin/provisioner prepare-writer-confirmation >"$grant_update" || die "writer recovery unconfirmed"
          [[ -s "$grant_update" && $(wc -c <"$grant_update") -le 16384 ]] || die "invalid recovery proposal"
        else
        python3 -I - "$confirm_writer" "$grant_update" <<'PYCONFIRM' || die "invalid writer confirmation"
import os, stat, sys
from pathlib import Path
src, dst = map(Path, sys.argv[1:])
st = src.lstat()
if st.st_mode != (stat.S_IFREG | 0o600) or st.st_uid != os.geteuid() or st.st_nlink != 1 or not 0 < st.st_size <= 16384:
    sys.exit(1)
with dst.open("wb") as out:
    out.write(src.read_bytes())
    out.flush()
    os.fsync(out.fileno())
PYCONFIRM
        fi
      fi
      if [[ -n "$grant_dir" ]]; then
        prepare_grants
      elif [[ ! -d "$writer_dir" || ! -f "$writer_dir/writer-ingress.json" || -L "$writer_dir/writer-ingress.json" ]]; then
        die "prestage the private writer-ingress.json in STATE_DIR-writer"
      fi
      ;;
    off) writer_ingress=off ;;
    *) die "expected --ha-writer-ingress on or off" ;;
  esac
  if [[ "$writer_gates" == off ]]; then writer_gates=''; fi
  if [[ -n "$writer_gates" ]]; then
    [[ -n "$writer_image" && "$writer_ingress" == on && "$writer_gates" =~ ^[0-9.:]+,[0-9.:]+,[0-9.:]+$ ]] || die "expected three private gate addresses, writer image and local ingress"
  fi
  if [[ "$singleton_gates" == off ]]; then singleton_gates=''; fi
  if [[ -n "$singleton_gates" ]]; then
    [[ -n "$s3_gate" && "$s3_gate" != off && "$singleton_gates" =~ ^([0-9.]+,){3}[0-9]+,[0-9]+,[0-9]+$ ]] || die "singleton gates require S3 gate and three task addresses, SQL port, S3 port and limit"
  fi
  if [[ "$s3_gate" == off ]]; then s3_gate=''; fi
  if [[ -n "$s3_gate" ]]; then
    [[ -n "$writer_gates" && "$s3_gate" =~ ^[0-9]+,[0-9.]+:[0-9]+,[0-9.]+,[0-9]+$ ]] || die "S3 gate requires writer gates and PORT,UPSTREAM,LB_IP,LIMIT"
  fi
  case "${ha_apps:-off}" in
    on) [[ -n "$writer_image" ]] || die "HA apps require writer support" ;;
    off) ha_apps=off ;;
    *) die "expected --ha-apps on or off" ;;
  esac
  if [[ "$storage_file" == off ]]; then storage_file=''; fi
  if [[ -n "$storage_file" ]]; then
    [[ "$ha_apps" == on ]] || die "HA Storage requires HA apps"
    check_storage_file
  fi
  case "${ha_read_replicas:-off}" in
    on) [[ "$ha_apps" == on ]] || die "HA read replicas require HA apps" ;;
    off) ha_read_replicas=off ;;
    *) die "expected --ha-read-replicas on or off" ;;
  esac
  case "${ha_app_logs:-off}" in
    on) [[ "$ha_apps" == on ]] || die "HA app logs require HA apps" ;;
    off) ha_app_logs=off ;;
    *) die "expected --ha-app-logs on or off" ;;
  esac
  profile=${profile:-${SUPABASE_RUNTIME_PROFILE:-compact}}
  [[ "$profile" == compact || "$profile" == upstream ]] || die "invalid runtime profile"
  if [[ -n "$nginx_file" ]]; then check_nginx_file; fi
  if [[ "$takeover_dir" == off ]]; then takeover_dir=''; fi
  if [[ -n "$takeover_dir" ]]; then prepare_takeover; fi
elif [[ -n "$nginx_file$profile$etcd_image$seed_image$primary_image$standby_image$writer_image$writer_gates$s3_gate$singleton_gates$writer_ingress$grant_dir$ha_apps$ha_app_logs$ha_read_replicas$storage_file$takeover_dir" ]]; then
  die "etcd, Nginx token and runtime profile require --runtime"
fi
mkdir -p "$root"
if [[ "$action" == join ]]; then
  join_args=(-e NODE_ACTION=join -e "NODE_MANAGER_URL=$manager")
  if [[ -n "$ca" ]]; then join_args+=(-v "$ca:/manager-ca.pem:ro" -e NODE_CA_FILE=/manager-ca.pem); fi
  if [[ -t 0 ]]; then
    IFS= read -rs -p 'Invitation token: ' token
    printf '\n' >&2
  else
    IFS= read -r token || [[ -n "$token" ]] || die "invitation is missing"
  fi
  [[ -n "$token" && ${#token} -le 256 ]] || die "invalid invitation"
  printf '%s\n' "$token" | docker run --rm -i "${common[@]}" -v "$state:/node" "${join_args[@]}" "$image"
  unset token
fi

# Check the selected image and files before replacing the current Agent.
# Docker, host networking and the Nginx socket are available only to serve.
agent=("${common[@]}" -v "$state:/node:ro")
check=(-e NODE_ACTION=check)
serve=(--mount type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock,readonly
  --tmpfs /run/node:rw,nosuid,noexec,mode=0700 -e NODE_READY_FILE=/run/node/listening)
if [[ "$mode" == runtime ]]; then
  if [[ -n "$takeover_dir" ]]; then
    agent+=(--mount "type=bind,source=$takeover_dir,target=/node-takeover,readonly"
      -e NODE_HA_TAKEOVER_DIR=/node-takeover)
    serve+=(--add-host "dcs-a:$dcs_a" --add-host "dcs-b:$dcs_b" --add-host "dcs-c:$dcs_c")
    if [[ "$writer_ingress" != on && -n "$standby_image" ]]; then
      check+=(-e "NODE_HA_ETCD_IMAGE=$etcd_image" -e "NODE_HA_STANDBY_IMAGE=$standby_image" -e "NODE_HA_PRIMARY_IMAGE=$primary_image" -e "NODE_HA_SEED_IMAGE=$seed_image")
    fi
  fi
  if [[ "$writer_ingress" == on ]]; then
    # Check the authorization against the enrolled identity without taking the
    # running Agent's writer lock or publishing a replacement term.
    agent+=(-e NODE_HA_WRITER_INGRESS=1 -e NODE_HA_WRITER_DIR=/node-writer)
    check+=(--mount "type=bind,source=$writer_check_dir,target=/node-writer,readonly"
      -e "NODE_HA_ETCD_IMAGE=$etcd_image" -e "NODE_HA_STANDBY_IMAGE=$standby_image"
      -e "NODE_HA_PRIMARY_IMAGE=$primary_image" -e "NODE_HA_SEED_IMAGE=$seed_image")
    serve+=(--mount "type=bind,source=$writer_dir,target=/node-writer")
    if [[ -s "$grant_update" ]]; then
      [[ -n "$takeover_dir$confirm_writer" ]] || die "grant history transition requires takeover preflight"
      check+=(--mount "type=bind,source=$grant_update,target=/node-writer/writer-ingress.json,readonly")
    fi
    if [[ -n "$grant_dir" ]]; then
      for file in grant-server.crt grant-server.key grant-client-ca.crt; do
        mount="type=bind,source=$grant_dir/$file,target=/node-writer/$file,readonly"
        check+=(--mount "$mount")
        serve+=(--mount "$mount")
      done
    fi
  fi
  if [[ -n "$seed_image" ]]; then serve+=(-e "NODE_HA_SEED_IMAGE=$seed_image"); fi
  if [[ -n "$primary_image" ]]; then serve+=(-e "NODE_HA_PRIMARY_IMAGE=$primary_image"); fi
  if [[ -n "$standby_image" ]]; then serve+=(-e "NODE_HA_STANDBY_IMAGE=$standby_image"); fi
  if [[ "$ha_read_replicas" == on ]]; then serve+=(-e NODE_HA_READ_REPLICAS=1); fi
  if [[ "$ha_app_logs" == on ]]; then serve+=(-e NODE_HA_APP_LOGS=1); fi
  if [[ "$ha_apps" == on ]]; then serve+=(-e NODE_HA_APPS=1); fi
  if [[ -n "$storage_file" ]]; then
    serve+=(--env-file "$storage_file")
    if [[ -n "$storage_ca" ]]; then
      # The Agent asks the host Docker daemon to bind the very same CA into Storage.
      serve+=(--mount "type=bind,source=$storage_ca,target=$storage_ca,readonly")
    fi
  fi
  if [[ -n "$writer_gates" ]]; then
    agent+=(-e "NODE_HA_WRITER_GATES=$writer_gates")
    if [[ -n "$singleton_gates" ]]; then agent+=(-e "NODE_HA_SINGLETON_GATES=$singleton_gates"); fi
    if [[ -n "$s3_gate" ]]; then agent+=(-e "NODE_HA_S3_GATE=$s3_gate"); fi
    check+=(-e "NODE_HA_WRITER_IMAGE=$writer_image")
  fi
  if [[ -n "$writer_image" ]]; then serve+=(-e "NODE_HA_WRITER_IMAGE=$writer_image"); fi
  if [[ -n "$etcd_image" ]]; then serve+=(-e "NODE_HA_ETCD_IMAGE=$etcd_image"); fi
  if [[ -n "$backup_root" ]]; then
    agent+=(--mount "type=bind,source=$backup_root,target=/node-backups"
      --mount "type=bind,source=$backup_key,target=/node-backup-key,readonly"
      -e DATABASE_BACKUP_ROOT=/node-backups -e DATABASE_BACKUP_KEY_FILE=/node-backup-key)
  fi
  agent+=(-e NODE_RUNTIME=enabled -e "NODE_PROJECT_ROOT=$root" -v "$root:$root:rw"
    -e "PROVISIONER_IMAGE_REF=$image" -e "SUPABASE_RUNTIME_PROFILE=$profile"
    --tmpfs /tmp:rw,nosuid,nodev,mode=1777 --cap-add DAC_OVERRIDE --cap-add FOWNER)
  if [[ -n "$nginx_file" ]]; then
    agent+=(-v "$nginx_file:/node-nginx-token:ro" -e NODE_NGINX_TOKEN_FILE=/node-nginx-token)
    serve+=(-v /run/supabase-manager:/run/supabase-manager:ro)
  fi
else
  agent+=(-v "$root:/projects:ro" -e NODE_PROJECT_ROOT=/projects)
fi
expected=''
if [[ -n "$confirm_writer" ]]; then
  check+=(-e NODE_HA_CONFIRM_WRITER=1)
  expected=ha-confirm-writer-v1-ready
elif [[ -n "$takeover_dir" ]]; then
  expected=ha-takeover-v1-ready
fi
if [[ -n "$writer_gates" ]]; then
  if [[ -n "$expected" ]]; then expected+=$'\n'; fi
  expected+=ha-writer-gates-v1-ready
  if [[ -n "$singleton_gates" ]]; then expected+=$'\nha-singleton-gates-v1-ready'; fi
  if [[ -n "$s3_gate" ]]; then expected+=$'\nha-s3-gate-v1-ready'; fi
fi
if [[ -n "$backup_root" ]]; then
  if [[ -n "$expected" ]]; then expected+=$'\n'; fi
  expected+=node-backup-v1-ready
fi
if [[ -n "$expected" ]]; then
  capability=$(docker run --rm --network none "${agent[@]}" "${check[@]}" "$image") || die "HA preflight failed"
  [[ "$capability" == "$expected" ]] || die "image did not confirm requested HA capabilities"
else
  docker run --rm --network none "${agent[@]}" "${check[@]}" "$image"
fi
if [[ -n "$grant_stage" ]]; then
  # The first install publishes only after the Agent has validated the complete
  # authorization, keys and enrollment. Never replace a prior journal.
  [[ ! -e "$writer_dir" && ! -L "$writer_dir" ]] || die "writer directory changed during preflight"
  mv "$grant_stage" "$writer_dir"
  grant_stage=''
fi
if [[ -n "$term_stage" ]]; then
  [[ "$(docker container ls -aq --no-trunc --filter "name=^/${name}$")" == "$existing" ]] || die "Agent changed during preflight"
  printf 'Retaining next-term enrollment in %s\n' "$term_stage" >&2
  term_stage=''
fi
stop_owned
if [[ -s "$grant_update" ]]; then
  mv "$grant_update" "$writer_dir/writer-ingress.json"
  grant_update=''
fi
cid=$(docker run -d --name "$name" --label "$owner=$state" --label "org.supabase-manager.project-root=$root" \
  --label "org.supabase-manager.backup-root=$backup_root" --label "org.supabase-manager.backup-key-file=$backup_key" \
  --label "org.supabase-manager.ha-read-replicas=$ha_read_replicas" \
  --label "org.supabase-manager.ha-app-logs=$ha_app_logs" \
  --label "org.supabase-manager.ha-storage-env-file=$storage_file" \
  --label "org.supabase-manager.ha-apps=$ha_apps" \
  --label "org.supabase-manager.ha-writer-grant-dir=$grant_dir" \
  --label "org.supabase-manager.ha-takeover-dir=$takeover_dir" \
  --label "org.supabase-manager.ha-writer-ingress=$writer_ingress" \
  --label "org.supabase-manager.ha-singleton-gates=$singleton_gates" \
  --label "org.supabase-manager.ha-s3-gate=$s3_gate" \
  --label "org.supabase-manager.ha-writer-gates=$writer_gates" \
  --label "org.supabase-manager.ha-writer-image=$writer_image" \
  --label "org.supabase-manager.ha-standby-image=$standby_image" --label "org.supabase-manager.ha-primary-image=$primary_image" --label "org.supabase-manager.ha-seed-image=$seed_image" --label "org.supabase-manager.ha-etcd-image=$etcd_image" --label "org.supabase-manager.node-mode=$mode" --label "org.supabase-manager.node-image=$image" \
  --label "org.supabase-manager.nginx-token-file=$nginx_file" --label "org.supabase-manager.runtime-profile=$profile" \
  --restart unless-stopped --network host "${agent[@]}" "${serve[@]}" \
  -e NODE_ACTION=serve "$image") || die "Agent startup failed. Fix the host and retry start"
# Detached docker run can succeed before the process binds its private IP.
# The ready marker is in per-start tmpfs and appears only after listen succeeds.
for ((attempt=0; attempt<20; attempt++)); do
  status=$(docker container inspect --format '{{.State.Status}}:{{.RestartCount}}' "$cid")
  [[ "$status" == running:0 ]] || break
  if docker exec "$cid" sh -c 'test -f /run/node/listening'; then
    printf 'Node Agent is listening (%s)\n' "$cid"
    exit 0
  fi
  sleep 0.5
done
die "Agent did not start. Check docker logs $name and the private IP/port, then retry start with the saved identity"

#!/usr/bin/env bash
# Optional Linux/systemd bootstrap. No downloads, upgrades or cluster resets.
set -euo pipefail
set +x
umask 077
ess_root=/opt/sbi

usage() {
  cat <<'HELP'
Usage: bootstrap.sh init [--starter] --bundle DIR --digest SHA256
       bootstrap.sh join-agent|join-server --bundle DIR --digest SHA256 \
         --server https://HOST:6443 --token-file FILE
SSH join-agent or join-server --starter [--witness|--mixed]: --join-guard HEX --cleanup-worker --parent-digest SHA256
Use --starter on both data servers (init and join-server) for the small cluster profile.
Use a trusted external bundle digest and a root-owned 0600/0400 secure K3s
token file. Provision each host separately. Retry with the same arguments.
HELP
}

fail() { echo "K3s bootstrap: $*" >&2; exit 1; }

# Ubuntu 26.04 stacks unlabelled runc transitions. The resulting stacked
# container label cannot send PostgreSQL's own checkpoint signals.
map_k3s_runc() {
  [[ -r /proc/sys/kernel/apparmor_restrict_unprivileged_unconfined &&
     $(cat /proc/sys/kernel/apparmor_restrict_unprivileged_unconfined) == 1 ]] || return 0
  python3 -I - "$state" <<'SBI_RUNC'
import os, re, subprocess, sys, tempfile
from pathlib import Path

def map_runtime(state, binary, profile, profiles):
    target = binary.resolve(strict=True)
    if not re.fullmatch(r'/var/lib/rancher/k3s/data/[0-9a-f]{64}/bin/runc', str(target)):
        raise ValueError('Unexpected K3s runtime path')
    for path in (target, *target.parents, profile, *profile.parents):
        if path.is_symlink() or path.stat().st_uid or path.stat().st_mode & 0o022:
            raise ValueError('Unsafe runtime or profile owner or permissions')
    if not target.is_file() or not os.access(target, os.X_OK) or not profile.is_file():
        raise ValueError('Missing K3s runtime or Ubuntu runc profile')
    original = profile.read_bytes()
    header = b'profile runc /usr/{bin,sbin}/runc flags=(unconfined) {'
    replacement = b'profile runc /{usr/bin/runc,usr/sbin/runc,' + bytes(target)[1:] + b'} flags=(unconfined) {'
    mapped = replacement in original.splitlines()
    if not mapped and original.splitlines().count(header) != 1:
        raise ValueError('Unknown runc profile. Review K3s AppArmor mapping before deployment.')
    def load(path, mode):
        subprocess.run(['apparmor_parser', mode, '-T', str(path)], check=True)
    if not mapped:
        backup = Path(tempfile.mkdtemp(prefix='runc-', dir=state))
        (backup/'original').write_bytes(original)
        candidate = backup/'candidate'
        candidate.write_bytes(original.replace(header, replacement, 1))
        load(candidate, '-Q')
    def publish(content):
        with tempfile.NamedTemporaryFile(dir=profile.parent, prefix='.sbi-', delete=False) as f:
            f.write(content)
            os.fchmod(f.fileno(), profile.stat().st_mode & 0o777)
        os.replace(f.name, profile)
    if not mapped:
        if profile.read_bytes() != original:
            raise ValueError('Ubuntu profile changed during installation')
        publish(candidate.read_bytes())
    try:
        load(profile, '-r')
        if 'runc (unconfined)' not in profiles.read_text().splitlines():
            raise ValueError('Ubuntu runc profile did not load')
    except BaseException:
        if not mapped:
            publish(original)
            load(profile, '-r')
        raise

map_runtime(Path(sys.argv[1]), Path('/var/lib/rancher/k3s/data/current/bin/runc'),
            Path('/etc/apparmor.d/runc'), Path('/sys/kernel/security/apparmor/profiles'))
SBI_RUNC
}

check_host() {
  [[ $EUID == 0 && $(uname -s) == Linux && -d /run/systemd/system ]] ||
    fail 'requires root on a Linux systemd host'
  for cmd in flock systemctl python3 sha256sum install timeout; do
    command -v "$cmd" >/dev/null || fail "missing $cmd"
  done
}

check_new_host() {
  local path
  for path in "$binary" "$data" "$config" /etc/rancher/node \
    /usr/local/bin/k3s-{killall,uninstall,agent-uninstall}.sh \
    /etc/systemd/system/k3s{,-agent}.service{,.env,.d}; do
    [[ ! -e $path && ! -L $path ]] || fail "unmanaged K3s installation at $path"
  done
  if command -v k3s >/dev/null || systemctl cat k3s.service >/dev/null 2>&1 ||
     systemctl cat k3s-agent.service >/dev/null 2>&1; then
    fail 'existing K3s installation'
  fi
  python3 -I - "$role" <<'PY'
import socket, sys
ports = [10250, 6444]
if sys.argv[1] != "join-agent":
    ports.extend([6443, 2379, 2380])
for port in ports:
    try:
        with socket.socket() as s:
            s.bind(("", port))
    except OSError:
        sys.exit("K3s port unavailable: %d" % port)
PY
}

# Credentials never appear in argv, generated service environment or state logs.
stage_token() {
  python3 -I - "$server" "$token" "$tmp/token" <<'PY'
import os, re, stat, sys
url, source, target = sys.argv[1:]
label = r"[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?"
if not re.fullmatch(r"https://" + label + r"(?:\." + label + r")*:6443", url):
    sys.exit("Expected https://HOST:6443")
fd = os.open(source, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
with os.fdopen(fd, "rb") as f:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode) or st.st_uid != os.geteuid() or stat.S_IMODE(st.st_mode) not in (0o400, 0o600):
        sys.exit("Use a private root-owned token file (0400 or 0600)")
    value = f.read(4097)
if len(value) > 4096 or not re.fullmatch(rb"K10[0-9a-f]{64}::[!-~]+\n?", value):
    sys.exit("Expected a secure K3s token including the cluster CA hash")
with open(target,"xb") as f:
    f.write(value.rstrip(b"\n") + b"\n")
PY
}

verify_bundle() {
  version=$(python3 -I "$script_dir/bundle.py" verify --bundle "$1" --digest "$digest")
}

check_version() {
  local output
  output=$(env -i PATH="$PATH" HOME=/root "$1" --version) || fail 'cannot read K3s version'
  [[ $output == "k3s version $version "* ]] || fail 'K3s binary does not match bundle version'
}

stage_bundle() {
  local name
  if [[ $role == join-agent && $bundle == "$ess_root/offline" &&
        -f "$ess_root/.ess-stage" && ! -L "$ess_root/.ess-stage" &&
        $(cat "$ess_root/.ess-stage") =~ ^i-[a-z0-9]{1,62}-$digest$ ]]; then
    # ESS has already verified the incoming archive before publishing it.
    version=$(python3 -I "$script_dir/bundle.py" verify --bundle "$bundle" --digest "$digest" \
      --snapshot "$tmp/bundle")
  else
    verify_bundle "$bundle"
    mkdir "$tmp/bundle"
    for name in k3s install.sh manifest.json "$archive" workloads.tar; do
      if [[ $name == workloads.tar && ! -e "$bundle/$name" ]]; then continue; fi
      cp -P "$bundle/$name" "$tmp/bundle/$name"
    done
    verify_bundle "$tmp/bundle"
  fi
  chmod 0700 "$tmp/bundle/k3s"
  check_version "$tmp/bundle/k3s"
}

# Keep the verified, importable copies under agent/images for offline restarts.
# A receipt precedes the first unlink so a power loss midway is recoverable.
worker_images() {
  timeout 15 env -i PATH="$PATH" HOME=/root "$binary" ctr --namespace k8s.io images check |
    awk '$4 == "complete" {sub(/^docker[.]io\//, "", $1); sub(/^library\//, "", $1); print $1}'
}

worker_payload() {
  python3 -IB - "$script_dir" "$bundle" "$state" "$data" "$binary" "$digest" "$archive" "$tmp" "$1" <<'WORKER_PAYLOAD'
import hashlib, json, os, re, sys
from pathlib import Path
scripts, source, state, data, binary, expected, archive, temp, mode = sys.argv[1:]
sys.path.insert(0, scripts)
from bundle import check_workloads, small, transfer, require
source, state, temp = map(Path, (source, state, temp))
images = Path(data)/'agent/images'
for directory in (source, images, Path(binary).parent):
    require(directory.resolve(strict=True) == directory.absolute() and
            directory.stat().st_uid == os.geteuid() and not directory.stat().st_mode & 0o022,
            'Unsafe worker installation directory')
raw = small(source/'manifest.json')
require(hashlib.sha256(raw).hexdigest() == expected, 'Worker manifest changed')
doc = json.loads(raw)
files = doc['files']
require(set(files) in ({archive, 'workloads.tar', 'k3s', 'install.sh'}, {archive, 'k3s', 'install.sh'}), 'Unexpected worker bundle')
require(transfer(source/'install.sh') == files['install.sh'], 'Worker installer changed')
copies = {archive: images/archive, 'k3s': Path(binary)}
if 'workloads.tar' in files:
    copies['workloads.tar'] = images/'workloads.tar'
for name, installed in copies.items():
    require(transfer(installed) == files[name], 'Worker copy changed: ' + name)
if mode == 'retry':
    print(doc['version'])
    sys.exit(0)
require((state/'ready').is_file(), 'Worker is not ready')
present = {tag.removeprefix('docker.io/').removeprefix('library/') for tag in (temp/'worker-images').read_text().splitlines()}
required = {tag.removeprefix('docker.io/').removeprefix('library/') for tag in check_workloads(copies['workloads.tar'], doc['arch'])} if 'workloads.tar' in copies else set()
require(required <= present and any(tag.startswith('rancher/mirrored-pause:') for tag in present),
        'Waiting for imported worker images; offline files retained')
receipt = state/'cleanup-started'
remove = []
for name in copies:
    path = source/name
    if not path.exists() and not path.is_symlink() and receipt.is_file():
        continue
    require(transfer(path) == files[name], 'Staged file changed: ' + name)
    remove.append(path)
# Only unlink named, verified duplicates from the SSH staging tree.
(temp/'receipt').write_text(expected+'\n')
os.replace(temp/'receipt', receipt)
for path in remove:
    path.unlink()
WORKER_PAYLOAD
}

check_worker_source() {
  [[ $bundle == "$ess_root/offline" && -f "$ess_root/.ssh-release" &&
     ! -L "$ess_root/.ssh-release" && $(cat "$ess_root/.ssh-release") =~ ^[0-9a-f]{64}$ &&
     ! -e "$ess_root/.ess-stage" ]] || fail 'expected an SSH-staged worker bundle'
}

cleanup_worker() {
  check_worker_source
  # Ready can precede the completion of the asynchronous archive import.
  local attempt
  python3 -IB - "$script_dir" "$data/agent/images/workloads.tar" "$bundle/manifest.json" >"$tmp/required" <<'TAGS'
import json, sys
from pathlib import Path
sys.path.insert(0, sys.argv[1])
from bundle import check_workloads
doc = json.loads(Path(sys.argv[3]).read_bytes())
if 'workloads.tar' not in doc['files']:
    sys.exit(0)
for tag in check_workloads(Path(sys.argv[2]), doc['arch']):
    print(tag.removeprefix('docker.io/').removeprefix('library/'))
TAGS
  for ((attempt=0;attempt<30;attempt++)); do
    if worker_images >"$tmp/worker-images" &&
       grep -Eq '^(docker[.]io/)?rancher/mirrored-pause:' "$tmp/worker-images" &&
       ! grep -Fvx -f "$tmp/worker-images" "$tmp/required" >/dev/null; then
      worker_payload cleanup
      return
    fi
    sleep 2
  done
  fail 'Waiting for imported worker images; offline files retained'
}

ready() {
  local args=("--kubeconfig=$config/k3s.yaml") i status
  # The K3s multi-call binary also supports distributions that only dispatch
  # embedded kubectl by argv[0]. Never pick a user's current context.
  ln -s "$binary" "$tmp/kubectl"
  if [[ $role == join-agent || $witness == true ]]; then
    args=("--kubeconfig=$data/agent/kubelet.kubeconfig")
  fi
  for ((i=0;i<60;i++)); do
    if systemctl is-active --quiet "$unit" &&
      status=$(env -i PATH="$PATH" HOME=/root "$tmp/kubectl" "${args[@]}" --request-timeout=3s get node "$node" \
        -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null) &&
      [[ $status == True ]]; then return; fi
    sleep 2
  done
  fail "node $node not Ready; inspect journalctl -u $unit and retry"
}

small_mixed_host() {
  local total
  total=$(awk '/^MemTotal:/{print $2}' /proc/meminfo)
  [[ $total =~ ^[0-9]+$ ]] || fail 'cannot read host memory'
  ((total < 3072 * 1024))
}

install_service() {
  local args=(server --disable=traefik --disable=servicelb)
  if [[ $role == join-agent ]]; then args=(agent); fi
  if [[ $role == init ]]; then
    args+=(--cluster-init)
  else
    args+=(--server "$server" --token-file "$state/token")
  fi
  if [[ $witness == true ]]; then
    args+=(--disable-apiserver --disable-scheduler --disable-controller-manager)
  elif [[ $starter == true ]]; then
    args+=(--kube-controller-manager-arg=node-monitor-grace-period=22s
           --kube-controller-manager-arg=node-monitor-period=2s
           --kubelet-arg=node-status-update-frequency=4s)
  fi
  if [[ $compact == true ]]; then
    # Keep kubelet and OS headroom out of the schedulable application budget.
    args+=(--node-label supabase-manager.io/compact-mixed=true
           --kubelet-arg=kube-reserved=memory=320Mi
           --kubelet-arg=system-reserved=memory=256Mi)
  fi
  if [[ -n $join_guard ]]; then
    args+=(--node-taint "supabase-manager.io/join=$join_guard:NoSchedule")
  fi
  args+=(--node-name "$node")
  # Do not inherit K3S_*, proxy settings, or INSTALL_K3S_* overrides.
  env -i PATH="$PATH" HOME=/root INSTALL_K3S_SKIP_DOWNLOAD=true \
    INSTALL_K3S_SKIP_SELINUX_RPM=true INSTALL_K3S_SKIP_START=true INSTALL_K3S_SKIP_ENABLE=true \
    INSTALL_K3S_BIN_DIR="${binary%/*}" sh "$tmp/bundle/install.sh" "${args[@]}"
  if [[ $starter == true ]]; then
    printf '\nGOGC=25\nGOMEMLIMIT=320MiB\nGOMAXPROCS=2\nGODEBUG=disablethp=1\n' >>"$units/$unit.service.env"
  fi
}

bootstrap() {
  local cleanup=false parent_digest=''
  local starter=false witness=false mixed=false compact=false join_guard='' role=${1:-} bundle='' digest='' server='' token='' unit=k3s node arch archive version
  case "$role" in
    --help|-h) usage; return ;;
    init|join-server) ;;
    join-agent) unit=k3s-agent ;;
    *) usage >&2; exit 2 ;;
  esac
  shift
  if [[ $# == 1 && ( $1 == --help || $1 == -h ) ]]; then
    usage
    return
  fi
  while (($#)); do
    if [[ $1 == --cleanup-worker ]]; then
      [[ $role != init && $cleanup == false ]] || fail 'expected --cleanup-worker once on an agent'
      cleanup=true
      shift
      continue
    fi
    if [[ $1 == --mixed ]]; then
      [[ $role == join-server && $mixed == false ]] || fail 'expected one mixed server'
      mixed=true
      shift
      continue
    fi
    if [[ $1 == --witness ]]; then
      [[ $role == join-server && $witness == false ]] || fail 'expected one witness server'
      witness=true
      shift
      continue
    fi
    if [[ $1 == --starter ]]; then
      [[ $role != join-agent && $starter == false ]] || fail 'expected --starter once on a data server'
      starter=true
      shift
      continue
    fi
    [[ $# -ge 2 && -n $2 ]] || fail 'missing argument'
    case "$1" in
      --bundle) [[ -z $bundle ]] || fail 'duplicate argument'; bundle=$2 ;;
      --parent-digest) [[ -z $parent_digest && $2 =~ ^[0-9a-f]{64}$ ]] || fail 'invalid parent digest'
        parent_digest=$2 ;;
      --digest) [[ -z $digest ]] || fail 'duplicate argument'; digest=$2 ;;
      --server) [[ -z $server ]] || fail 'duplicate argument'; server=$2 ;;
      --join-guard) [[ $role != init && -z $join_guard && $2 =~ ^[0-9a-f]{32}$ ]] ||
          fail 'expected single agent join guard'; join_guard=$2 ;;
      --token-file) [[ -z $token ]] || fail 'duplicate argument'; token=$2 ;;
      *) fail 'unknown argument' ;;
    esac
    shift 2
  done
  [[ -d $bundle && $digest =~ ^[0-9a-f]{64}$ ]] || fail 'expected bundle directory and SHA256'
  if [[ $role == init ]]; then
    [[ -z $server && -z $token ]] || fail 'init does not accept join parameters'
  else
    [[ -n $server && -n $token ]] || fail 'join requires server and token file'
  fi
  if [[ $mixed == true ]]; then
    [[ $witness == false && -n $join_guard ]] || fail 'expected guarded mixed data server'
    if small_mixed_host; then compact=true; fi
  fi
  if [[ $witness == true || ( $role == join-server && -n $join_guard ) ]]; then
    [[ $starter == true && $cleanup == true && -n $join_guard ]] || fail 'expected guarded starter server'
  fi
  check_host
  case $(uname -m) in
    x86_64|amd64) arch=amd64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) fail 'unsupported architecture' ;;
  esac
  archive="k3s-airgap-images-$arch.tar.zst"
  [[ ! -L $bundle ]] || fail 'bundle cannot be a symlink'
  bundle=$(cd -- "$bundle" && pwd -P)
  if [[ $cleanup == true ]]; then
    [[ -n $join_guard && -n $parent_digest ]] || fail 'expected a guarded SSH worker with parent digest'
    check_worker_source
  elif [[ -n $parent_digest ]]; then
    fail 'unexpected parent digest'
  fi
  node=$(hostname | tr '[:upper:]' '[:lower:]')
  [[ $node =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ && ${#node} -le 63 ]] ||
    fail 'set a unique DNS label hostname before installation'
  exec 9>"$lock"
  flock -n 9 || fail 'another bootstrap is running'
  [[ ! -L $state ]] || fail 'unexpected state symlink'
  if [[ ! -d $state ]]; then mkdir -m 0700 "$state"; fi
  python3 -I - "$state" <<'PY'
import os, stat, sys
st = os.lstat(sys.argv[1])
if st.st_uid != os.geteuid() or stat.S_IMODE(st.st_mode) != 0o700:
    sys.exit("K3s bootstrap state must be root-private")
PY
  tmp=$(mktemp -d "$state/tmp.XXXXXXXX")
  trap 'rm -rf -- "$tmp"' EXIT
  if [[ $role != init ]]; then stage_token; fi
  printf '%s\n' "$role" "$digest" "$server" "$node" >"$tmp/identity"
  if [[ $starter == true ]]; then echo starter-v1 >>"$tmp/identity"; fi
  if [[ $mixed == true ]]; then echo "mixed-v1 compact=$compact" >>"$tmp/identity"; fi
  if [[ $witness == true ]]; then echo witness-v1 >>"$tmp/identity"; fi
  if [[ -n $join_guard ]]; then echo "guard=$join_guard" >>"$tmp/identity"; fi
  if [[ -f $state/identity ]]; then
    if [[ -f $state/parent-digest || $cleanup == true ]]; then
      [[ -n $parent_digest && $(cat "$state/parent-digest") == "$parent_digest" ]] || fail 'parent digest changed'
    fi
    cmp -s "$state/identity" "$tmp/identity" || fail 'host role, cluster, hostname or bundle changed'
    if [[ $role != init ]]; then cmp -s "$state/token" "$tmp/token" || fail 'token changed'; fi
  else
    [[ ! -e $state/installed ]] || fail 'missing bootstrap identity'
    check_new_host
  fi

  if [[ -f $state/installed ]]; then
    if [[ $cleanup == true && -f $state/cleanup-started ]]; then
      [[ $(cat "$state/cleanup-started") == "$digest" ]] || fail 'cleanup receipt mismatch'
      version=$(worker_payload retry)
    else
      verify_bundle "$bundle"
    fi
    sha256sum -c --status "$state/installed" || fail 'installed files changed'
    [[ -d $data/agent ]] || fail 'managed node data missing'
    # Never turn loss of an initialized datastore into an empty new cluster.
    if [[ -e $state/ready && $role != join-agent ]]; then
      [[ -d $data/server/db/etcd/member && -s $data/server/token ]] ||
        fail 'server identity or embedded etcd data missing; restore before restart'
    fi
  else
    stage_bundle
    if [[ ! -f $state/identity ]]; then
      if [[ $role != init ]]; then mv "$tmp/token" "$state/token"; fi
      if [[ $cleanup == true ]]; then printf '%s\n' "$parent_digest" >"$state/parent-digest"; fi
      mv "$tmp/identity" "$state/identity"
    fi
    mkdir -p "${binary%/*}" "$data/agent/images"
    install -m 0755 "$tmp/bundle/k3s" "$binary"
    mv "$tmp/bundle/$archive" "$data/agent/images/$archive"
    if [[ -e $tmp/bundle/workloads.tar ]]; then
      mv "$tmp/bundle/workloads.tar" "$data/agent/images/workloads.tar"
    fi
    install_service
    sha256sum "$binary" "$units/$unit.service" "$units/$unit.service.env" >"$tmp/installed"
    mv "$tmp/installed" "$state/installed"
  fi
  check_version "$binary"
  # Only enable once all service files and the resumable installation record
  # exist. If systemd startup fails, a retry does not regenerate the unit.
  systemctl daemon-reload
  timeout 180 systemctl enable --now "$unit"
  if [[ ! -e $state/ready ]]; then map_k3s_runc; fi
  ready
  touch "$state/ready"
  if [[ $cleanup == true ]]; then cleanup_worker; fi
  echo "K3s $version $role: $node Ready"
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
  script_dir=$(cd "$(dirname "$0")" && pwd)
  state=/var/lib/supabase-manager-k3s
  lock=/run/supabase-manager-k3s.lock
  units=/etc/systemd/system
  data=/var/lib/rancher/k3s
  config=/etc/rancher/k3s
  binary=/usr/local/bin/k3s
  bootstrap "$@"
fi

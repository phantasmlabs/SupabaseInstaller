#!/usr/bin/env bash
# Install on the independent management host only. Never reset signing history.
set -euo pipefail
set +x
umask 077
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
die() { echo "$*" >&2; exit 1; }
usage() {
  cat <<'HELP'
Usage: sudo ./scripts/install-ha-witness.sh install --binary PATH --config-dir PATH
       sudo ./scripts/install-ha-witness.sh prepare-next-term --ha-handoff PATH --plan PATH [--ha-output-dir PATH]
       sudo ./scripts/install-ha-witness.sh activate-next-term --ha-handoff PATH --plan PATH
            --management PATH --confirm-writer-recovered
       sudo ./scripts/install-ha-witness.sh stop

Build a trusted Linux binary first: go build -o ha-witness ./apps/provisioner/cmd/ha-witness
Use a root-owned 0700 directory with only root-owned 0600 enrollment files.
Prepare reads the installed enrollment and two root-owned 0600 files. It emits
witness.json to stdout or a new private directory and leaves the service running.
Activate requires the installed management.json copy and explicit confirmation
that the current writer no longer depends on the old witness.
Install validates before replacement. Stop disables startup and preserves history.
HELP
}

action=${1:-}
case "$action" in
  --help|-h) usage; exit 0 ;;
  install|prepare-next-term|activate-next-term|stop) shift ;;
  *) usage >&2; exit 1 ;;
esac
binary='' config='' handoff='' plan='' output='' management='' confirmed=''
while (($#)); do
  if [[ $action == activate-next-term && $1 == --confirm-writer-recovered ]]; then
    [[ -z $confirmed ]] || die 'duplicate --confirm-writer-recovered'
    confirmed=yes
    shift
    continue
  fi
  [[ $# -ge 2 && -n "$2" && $2 != --* ]] || die 'invalid arguments'
  case "$action:$1" in
    install:--binary) [[ -z $binary ]] || die 'duplicate --binary'; binary=$2 ;;
    install:--config-dir) [[ -z $config ]] || die 'duplicate --config-dir'; config=$2 ;;
    activate-next-term:--management) [[ -z $management ]] || die 'duplicate --management'; management=$2 ;;
    prepare-next-term:--ha-handoff|activate-next-term:--ha-handoff) [[ -z $handoff ]] || die 'duplicate --ha-handoff'; handoff=$2 ;;
    prepare-next-term:--plan|activate-next-term:--plan) [[ -z $plan ]] || die 'duplicate --plan'; plan=$2 ;;
    prepare-next-term:--ha-output-dir) [[ -z $output ]] || die 'duplicate --ha-output-dir'; output=$2 ;;
    *) die 'unknown option' ;;
  esac
  shift 2
done
[[ $EUID == 0 && $(uname -s) == Linux ]] || die 'requires root on a Linux systemd host'
account=supabase-ha-witness
service=$account.service
unit=/etc/systemd/system/$service
base=/opt/$account
state=/var/lib/$account
marker='# Managed by install-ha-witness.sh'
[[ ! -L $base && ! -L $unit ]] || die 'unsafe witness installation path'
[[ $action != *-next-term || -d $base ]] || die 'no managed witness installed'
[[ -d $base ]] || install -d -m 0755 "$base"
[[ $(stat -c %u:%a "$base") == 0:755 ]] || die 'unsafe installation directory'
exec 9<"$base"
flock -n 9 || die 'another witness installation is running'
if [[ -e $unit ]]; then
  [[ -f $unit && $(head -n1 "$unit") == "$marker" ]] || die 'refusing to replace unmanaged service'
fi
if [[ $action == stop ]]; then
  [[ -f $unit ]] || die 'no managed witness installed'
  systemctl disable --now "$service"
  exit 0
fi
if [[ $action == *-next-term ]]; then
  [[ -n $handoff && -n $plan && -f $unit && -f $base/installed ]] || die 'provide both inputs for a managed witness'
  # Accept only the generated ExecStart layout. Never evaluate unit contents.
  mapfile -t entries < <(grep '^ExecStart=' "$unit")
  [[ ${#entries[@]} == 1 ]] || die 'missing unique witness release'
  release=${entries[0]#ExecStart=}
  release=${release%%/ha-witness *}
  [[ $release =~ ^/opt/supabase-ha-witness/release\.[a-zA-Z0-9]{8}$ &&
     ${entries[0]} == "ExecStart=$release/ha-witness serve --config-dir $release/config --state-dir $state" &&
     ! -L $release && -f $release/.managed-release && $(stat -c %u:%a "$release") == 0:755 &&
     -f $release/ha-witness && ! -L $release/ha-witness && $(stat -c %u:%a "$release/ha-witness") == 0:755 ]] ||
    die 'invalid managed witness release'
else
  [[ -f $binary && ! -L $binary && -x $binary ]] || die 'provide an executable witness binary'
  [[ -d $config && ! -L ${config%/} && $(stat -c %u:%a -- "$config") == 0:700 ]] || die 'unsafe configuration directory'
  [[ -f $config/witness.json ]] || die 'missing witness.json'
fi
if ! getent passwd "$account" >/dev/null; then
  [[ ! -f $unit && ! -e $state ]] || die 'restore original witness account before continuing'
  useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$account"
fi
uid=$(id -u "$account")
[[ $uid != 0 && $(id -gn "$account") == "$account" && $(getent passwd "$account") == *:/nonexistent:/usr/sbin/nologin ]] || die 'unsafe witness account'
if [[ ! -e $state ]]; then
  [[ ! -e $unit && ! -L $state && ! -e $base/installed ]] || die 'restore witness signing history before continuing'
  install -d -m 0700 -o "$account" -g "$account" "$state"
fi
[[ ! -L $state && -d $state && $(stat -c %u:%a "$state") == "$uid:700" ]] || die 'unsafe witness history directory'

if [[ $action == *-next-term ]]; then
  input() {
    local path=$1 limit=$2
    [[ $path == /* && -f $path && ! -L $path && $(realpath -e -- "$path") == "$path" ]] || return 1
    exec 8<"$path" || return 1
    [[ -f /proc/self/fd/8 && $(stat -Lc %u:%a:%h /proc/self/fd/8) == 0:600:1 ]] || return 1
    local size
    size=$(stat -Lc %s /proc/self/fd/8)
    (( size > 0 && size <= limit )) || return 1
    cat <&8
  }
  command=prepare-next-term
  if [[ $action == activate-next-term ]]; then
    [[ $confirmed == yes && -n $management ]] || die 'confirm writer recovery and provide active management configuration'
    command=verify-next-term
  fi
  # Keep integers exact. The witness strictly decodes the envelope and checks
  # the grant against the separately supplied installation plan.
  next_proposal() {
    local release=$1
    {
      printf '{"handoff":'
      input "$handoff" 16384 || exit 1
      printf ',"plan":'
      input "$plan" 32768 || exit 1
      if [[ $action == activate-next-term ]]; then
        printf ',"management":'
        input "$management" 8192 || exit 1
      fi
      printf '}'
    } | runuser -u "$account" -- "$release/ha-witness" "$command" --config-dir "$release/config" --state-dir "$state"
  }
  if [[ $action == activate-next-term ]]; then
    config=$release/config
    binary=$release/ha-witness
    [[ ! -L $config && $(stat -c %u:%a "$config") == "$uid:700" ]] || die 'invalid installed configuration'
  else
    proposal=$(next_proposal "$release") || die 'witness next-term proposal unavailable'
    [[ -n $proposal ]] || die 'empty witness proposal'
  fi
fi
if [[ $action == prepare-next-term ]]; then
  if [[ -z $output ]]; then
    printf '%s\n' "$proposal"
  else
    [[ $output == /* && $(realpath -m -- "$output") == "$output" &&
       $output != "$base"/* && $output != "$state"/* && ! -e $output && ! -L $output ]] ||
      die 'use a new output directory outside witness installation and history'
    parent=$(dirname -- "$output")
    [[ $(stat -c %u "$parent") == 0 && $((8#$(stat -c %a "$parent") & 022)) == 0 ]] ||
      die 'use a root-owned parent without group or other writes'
    mkdir -m 0700 -- "$output"
    (set -C; printf '%s\n' "$proposal" >"$output/witness.json")
  fi
  exit 0
fi

# Build the new release under a root-owned parent before changing the active unit.
release=$(mktemp -d "$base/release.XXXXXXXX")
pending=''
cleanup() {
  if [[ -n $pending ]]; then rm -f -- "$pending"; fi
  if ! grep -Fqx "ExecStart=$release/ha-witness serve --config-dir $release/config --state-dir $state" "$unit" 2>/dev/null; then
    rm -rf -- "$release"
  fi
}
trap cleanup EXIT
touch "$release/.managed-release"
install -m 0755 -- "$binary" "$release/ha-witness"
mkdir "$release/config"
shopt -s dotglob nullglob
if [[ $action == activate-next-term ]]; then
  # Copy credentials with the witness account's privileges. Never let root
  # follow paths supplied by a writable service directory.
  for file in witness.json witness.key {management,dcs}-client.{key,crt} {management,dcs}-server-ca.crt fence-server.{key,crt} fence-client-ca.crt; do
    source=$config/$file
    [[ -f $source && ! -L $source && $(stat -c %u:%a:%h -- "$source") == "$uid:600:1" ]] || die 'unsafe installed credential'
    runuser -u "$account" -- cat -- "$source" >"$release/config/$file"
    chown "$account:$account" "$release/config/$file"
  done
else
  for file in "$config"/*; do
    [[ -f $file && ! -L $file && $(stat -c %u:%a:%h -- "$file") == 0:600:1 ]] || die 'unsafe witness configuration file'
    install -m 0600 -o "$account" -g "$account" -- "$file" "$release/config/"
  done
fi
chown "$account:$account" "$release/config"
chmod 0755 "$release"
if [[ $action == activate-next-term ]]; then
  # Verify the exact credential snapshot being installed, before stopping the old unit.
  proposal=$(next_proposal "$release") || die 'witness and management enrollment mismatch'
  [[ -n $proposal ]] || die 'empty witness proposal'
  printf '%s\n' "$proposal" >"$release/next.json"
  chown "$account:$account" "$release/next.json"
  mv -fT "$release/next.json" "$release/config/witness.json"
fi
ready=$(runuser -u "$account" -- "$release/ha-witness" check --config-dir "$release/config" --state-dir "$state")
[[ $ready == ha-witness-v1-ready ]] || die 'witness preflight failed'

pending=$(mktemp "$unit.XXXXXXXX")
cat >"$pending" <<UNIT
$marker
[Unit]
Description=Supabase HA independent power and storage witness
Wants=network-online.target
After=network-online.target
ConditionPathIsDirectory=$state

[Service]
Type=notify
NotifyAccess=main
User=$account
Group=$account
ExecStart=$release/ha-witness serve --config-dir $release/config --state-dir $state
Restart=on-failure
RestartSec=5s
TimeoutStartSec=30s
UMask=0077
NoNewPrivileges=yes
CapabilityBoundingSet=
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ReadWritePaths=$state
ProtectHome=yes
ProtectKernelTunables=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX

[Install]
WantedBy=multi-user.target
UNIT
chmod 0644 "$pending"
# Never fall back to a previous term when activation is uncertain.
if [[ -f $unit ]]; then systemctl disable --now "$service"; fi
touch "$base/installed"
mv -fT "$pending" "$unit"
systemctl daemon-reload
if ! systemctl start "$service" || ! systemctl is-active --quiet "$service" || ! systemctl enable "$service"; then
  systemctl disable --now "$service"
  die 'witness activation failed; reconcile enrollment before retrying'
fi
for old in "$base"/release.????????; do
  if [[ $old != "$release" && ! -L $old && -f $old/.managed-release ]]; then
    rm -rf -- "$old"
  fi
done
echo "$service ready"

#!/usr/bin/env bash
# Dedicated management host. Never change device policy or invoke a fence.
set -euo pipefail
set +x
umask 077
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
die() { echo "$*" >&2; exit 1; }
usage() {
  cat <<'HELP'
Usage: sudo ./scripts/install-ha-management.sh prepare
       sudo ./scripts/install-ha-management.sh install --binary PATH --config-dir PATH
       sudo ./scripts/install-ha-management.sh prepare-next-term --ha-handoff PATH --plan PATH --witness PATH [--ha-output-dir DIR]
       sudo ./scripts/install-ha-management.sh activate-next-term --ha-handoff PATH --plan PATH --witness PATH --confirm-writer-recovered
       sudo ./scripts/install-ha-management.sh stop

Prepare creates the restricted service account and /opt/supabase-ha-management.
Provision the read-only adapter at /opt/supabase-ha-management/device before install.
Build the server with go build -o ha-management ./apps/provisioner/cmd/ha-management
Supply root-owned 0600 enrollment files inside a root-owned 0700 directory.
Prepare the new target using the signed grant, independent plan and proposed witness.json.
Print management.json or write it to a new directory. Activation verifies the inputs
again using the installed credentials. Confirm only after the writer no longer needs
the previous witness. No action changes the device adapter.
HELP
}
action=${1:-}
case "$action" in
  -h|--help) usage; exit 0 ;;
  prepare|install|stop|prepare-next-term|activate-next-term) shift ;;
  *) usage >&2; exit 1 ;;
esac
binary='' config='' handoff='' plan='' witness='' output='' confirmed=''
while (($#)); do
  if [[ $action == activate-next-term && $1 == --confirm-writer-recovered ]]; then
    [[ -z $confirmed ]] || die 'duplicate confirmation'
    confirmed=yes
    shift
    continue
  fi
  [[ $# -ge 2 && -n "$2" && $2 != --* ]] || die 'invalid arguments'
  case "$action:$1" in
    install:--binary) [[ -z $binary ]] || die 'duplicate --binary'; binary=$2 ;;
    install:--config-dir) [[ -z $config ]] || die 'duplicate --config-dir'; config=$2 ;;
    *-next-term:--ha-handoff) [[ -z $handoff ]] || die 'duplicate --ha-handoff'; handoff=$2 ;;
    *-next-term:--plan) [[ -z $plan ]] || die 'duplicate --plan'; plan=$2 ;;
    *-next-term:--witness) [[ -z $witness ]] || die 'duplicate --witness'; witness=$2 ;;
    prepare-next-term:--ha-output-dir) [[ -z $output ]] || die 'duplicate --ha-output-dir'; output=$2 ;;
    *) die 'unknown option' ;;
  esac
  shift 2
done

[[ $EUID == 0 && $(uname -s) == Linux ]] || die 'requires root on a Linux systemd host'
account=supabase-ha-management
service=$account.service
unit=/etc/systemd/system/$service
base=/opt/$account
marker='# Managed by install-ha-management.sh'
[[ ! -L $base && ! -L $unit ]] || die 'unsafe installation path'
if [[ $action == *-next-term ]]; then
  [[ -n $handoff && -n $plan && -n $witness && -d $base && -f $unit ]] ||
    die 'provide all three inputs for an installed management service'
  [[ $action != activate-next-term || $confirmed == yes ]] ||
    die 'confirm recovery of the new writer before replacing the old target'
fi
[[ -d $base ]] || install -d -m 0755 "$base"
[[ $(stat -c %u:%a "$base") == 0:755 ]] || die 'unsafe installation directory'
exec 9<"$base"
flock -n 9 || die 'another management installation is running'
if [[ -e $unit ]]; then
  [[ -f $unit && $(head -n1 "$unit") == "$marker" ]] || die 'unmanaged systemd unit'
fi
if [[ $action == stop ]]; then
  [[ -f $unit ]] || die 'no managed service installed'
  systemctl disable --now "$service"
  exit 0
fi
if ! getent passwd "$account" >/dev/null; then
  [[ ! -e $unit ]] || die 'restore the original service account'
  useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$account"
fi
[[ $(id -u "$account") != 0 && $(id -Gn "$account") == "$account" &&
   $(getent passwd "$account") == *:/nonexistent:/usr/sbin/nologin ]] || die 'unsafe service account'
if [[ $action == prepare ]]; then
  echo "prepared $account and $base"
  exit 0
fi
uid=0
if [[ $action == *-next-term ]]; then
  mapfile -t entries < <(grep '^ExecStart=' "$unit")
  [[ ${#entries[@]} == 1 ]] || die 'missing unique management release'
  current=${entries[0]#ExecStart=}
  current=${current%%/ha-management *}
  [[ $current =~ ^/opt/supabase-ha-management/release\.[a-zA-Z0-9]{8}$ &&
     ${entries[0]} == "ExecStart=$current/ha-management serve --config-dir $current/config" &&
     ! -L $current && -f $current/.managed-release && $(stat -c %u:%a "$current") == 0:755 &&
     $(stat -c %u:%a:%h "$current/ha-management") == 0:755:1 ]] || die 'invalid managed release'
  binary=$current/ha-management
  config=$current/config
  uid=$(id -u "$account")
fi
[[ -f $binary && -x $binary && ! -L $binary ]] || die 'provide a trusted Linux server executable'
[[ -d $config && $(realpath -e -- "$config") == "${config%/}" &&
   $(stat -c %u:%a -- "$config") == "$uid:700" ]] || die 'use a private absolute enrollment path without links'
[[ -f $base/device && ! -L $base/device &&
   $(stat -c %u:%a:%h "$base/device") =~ ^0:(755|555):1$ ]] || die 'install a root-owned read-only adapter first'

private_input() {
  local path=$1 limit=$2 size
  [[ $path == /* && -f $path && ! -L $path && $(realpath -e -- "$path") == "$path" ]] || return 1
  exec 8<"$path" || return 1
  [[ -f /proc/self/fd/8 && $(stat -Lc %u:%a:%h /proc/self/fd/8) == 0:600:1 ]] || return 1
  size=$(stat -Lc %s /proc/self/fd/8)
  (( size > 0 && size <= limit )) || return 1
  cat <&8
}

propose_target() {
  # Keep integers exact and never pass credentials or evidence in argv.
  {
    printf '{"handoff":'
    private_input "$handoff" 16384 || exit 1
    printf ',"plan":'
    private_input "$plan" 32768 || exit 1
    printf ',"witness":'
    private_input "$witness" 65536 || exit 1
    printf '}'
  } | runuser -u "$account" -- "$1/ha-management" prepare-next-term --config-dir "$1/config"
}

if [[ $action == prepare-next-term ]]; then
  proposal=$(propose_target "$current") || die 'management next-term proposal unavailable'
  [[ -n $proposal ]] || die 'empty management proposal'
  if [[ -z $output ]]; then
    printf '%s\n' "$proposal"
  else
    [[ $output == /* && $(realpath -m -- "$output") == "$output" &&
       $output != "$base"/* && ! -e $output && ! -L $output ]] || die 'use a new directory outside management installation'
    parent=$(dirname -- "$output")
    [[ $(stat -c %u "$parent") == 0 && $((8#$(stat -c %a "$parent") & 022)) == 0 ]] ||
      die 'use a private root-owned parent'
    mkdir -m 0700 -- "$output"
    (set -C; printf '%s\n' "$proposal" >"$output/management.json")
  fi
  exit 0
fi

release=$(mktemp -d "$base/release.XXXXXXXX")
pending=''
cleanup() {
  if [[ -n $pending ]]; then rm -f -- "$pending"; fi
  if ! grep -Fqx "ExecStart=$release/ha-management serve --config-dir $release/config" "$unit" 2>/dev/null; then
    rm -rf -- "$release"
  fi
}
trap cleanup EXIT
touch "$release/.managed-release"
install -m 0755 -- "$binary" "$release/ha-management"
mkdir "$release/config"
shopt -s dotglob nullglob
files=("$config"/*)
[[ ${#files[@]} == 4 ]] || die 'expected the four enrollment files only'
for name in management.json management-server.crt management-server.key management-client-ca.crt; do
  file=$config/$name
  [[ -f $file && ! -L $file && $(stat -c %u:%a:%h -- "$file") == "$uid:600:1" ]] || die 'unsafe or missing enrollment file'
  if [[ $action == activate-next-term ]]; then
    # The source files belong to the service UID. Never read them as root.
    runuser -u "$account" -- dd if="$file" iflag=nofollow,nonblock status=none bs=65537 count=1 >"$release/config/$name"
    chown "$account:$account" "$release/config/$name"
  else
    install -m 0600 -o "$account" -g "$account" -- "$file" "$release/config/"
  fi
done
chown "$account:$account" "$release/config"
chmod 0755 "$release"
if [[ $action == activate-next-term ]]; then
  # Validate the same isolated snapshot that will become the next release.
  propose_target "$release" >"$release/next.json" || die 'management next-term proposal unavailable'
  [[ -s $release/next.json ]] || die 'empty management proposal'
  chown "$account:$account" "$release/next.json"
  mv -fT "$release/next.json" "$release/config/management.json"
fi
ready=$(runuser -u "$account" -- "$release/ha-management" check --config-dir "$release/config")
[[ $ready == ha-management-v1-ready ]] || die 'management preflight failed'

pending=$(mktemp "$unit.XXXXXXXX")
cat >"$pending" <<UNIT
$marker
[Unit]
Description=Supabase HA read-only power and storage management bridge
Wants=network-online.target
After=network-online.target

[Service]
Type=notify
NotifyAccess=main
User=$account
Group=$account
ExecStart=$release/ha-management serve --config-dir $release/config
Restart=on-failure
RestartSec=5s
TimeoutStartSec=30s
UMask=0077
NoNewPrivileges=yes
CapabilityBoundingSet=
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
LimitCORE=0

[Install]
WantedBy=multi-user.target
UNIT
chmod 0644 "$pending"
# Never silently revert to an earlier host/volume/lease after a failed activation.
if [[ -f $unit ]]; then systemctl disable --now "$service"; fi
mv -fT "$pending" "$unit"
systemctl daemon-reload
if ! systemctl start "$service" || ! systemctl is-active --quiet "$service" || ! systemctl enable "$service"; then
  systemctl disable --now "$service"
  die 'management activation failed; reconcile enrollment before retrying'
fi
for old in "$base"/release.????????; do
  if [[ $old != "$release" && ! -L $old && -f $old/.managed-release ]]; then
    rm -rf -- "$old"
  fi
done
echo "$service ready"

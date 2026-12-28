#!/usr/bin/env bash
set -euo pipefail
set +x
umask 077

usage() {
  cat <<'HELP'
Usage: sudo ./scripts/install-supabase-node.sh ACTION [options]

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
  --help               Show this message.

Use a dedicated Linux host with Docker Engine and a private IP assigned to the host.
Start and join inherit omitted settings from the existing Agent container.
Repeat custom settings after stop removes the container. Keep the invitation out of argv.
HELP
}
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

case "${1:-}" in
  --help|-h) usage; exit 0 ;;
  # Preserve only the two legacy third-party login commands.
  k3s)
    shift
    dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/k3s" && pwd)
    case "${1:-}" in
      social-gateway) shift; exec /usr/bin/python3 -I -B "$dir/social_gateway.py" "$@" ;;
      social-resize) shift; exec /usr/bin/python3 -I -B "$dir/social_resize.py" "$@" ;;
      *) die "unsupported node operation" ;;
    esac
    ;;
  prepare|join|start|stop) action=$1; shift ;;
  *) usage >&2; exit 1 ;;
esac

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
state=/var/lib/supabase-manager-node
root=
backup_root='' backup_key=''
name=supabase-manager-node
owner=org.supabase-manager.node-state
default_image=supabase-manager-node:local
image='' mode='' profile='' nginx_file='' id='' address='' manager='' ca=''
while (($#)); do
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
    --backup-root) [[ -z "$backup_root" ]] || die "duplicate backup root"; backup_root=$2 ;;
    --backup-key-file) [[ -z "$backup_key" ]] || die "duplicate backup key"; backup_key=$2 ;;
    --project-root) root=$2 ;;
    --image) image=$2 ;;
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

if [[ -n "$root" ]]; then check_root "$root"; fi
if [[ -n "$image" ]]; then check_image "$image"; fi
if [[ "$action" == prepare || "$action" == stop ]]; then
  [[ -z "$mode$profile$nginx_file" ]] || die "runtime options require join or start"
fi
if [[ -n "$profile" ]]; then
  [[ "$profile" == compact || "$profile" == upstream ]] || die "invalid runtime profile"
fi
if [[ -n "$nginx_file" ]]; then check_path "$nginx_file"; fi
case "$action" in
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
  # Refuse replacement before stopping an agent that owns HA resources.
  legacy=$(docker container inspect --format '{{range $key, $value := .Config.Labels}}{{println $key $value}}{{end}}' "$existing")
  if grep -Eq '^org[.]supabase-manager[.]ha-[a-z-]+ [^ ]' <<<"$legacy"; then
    die "legacy HA agent must be managed with its original installer"
  fi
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
     "$backup_key" != "$root/"* && "$backup_key" != "$nginx_file" ]] ||
     die "use separate private backup, key, project and Agent paths"
  LC_ALL=C grep -Eq '^[[:xdigit:]]{64}$' "$backup_key" || die "invalid backup key file"
fi
if [[ "$mode" == runtime ]]; then
  profile=${profile:-${SUPABASE_RUNTIME_PROFILE:-compact}}
  [[ "$profile" == compact || "$profile" == upstream ]] || die "invalid runtime profile"
  if [[ -n "$nginx_file" ]]; then check_nginx_file; fi
elif [[ -n "$nginx_file$profile" ]]; then
  die "Nginx token and runtime profile require --runtime"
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
if [[ -n "$backup_root" ]]; then
  if [[ -n "$expected" ]]; then expected+=$'\n'; fi
  expected+=node-backup-v1-ready
fi
if [[ -n "$expected" ]]; then
  capability=$(docker run --rm --network none "${agent[@]}" "${check[@]}" "$image") || die "Agent preflight failed"
  [[ "$capability" == "$expected" ]] || die "image did not confirm requested backup capabilities"
else
  docker run --rm --network none "${agent[@]}" "${check[@]}" "$image"
fi
stop_owned
cid=$(docker run -d --name "$name" --label "$owner=$state" --label "org.supabase-manager.project-root=$root" \
  --label "org.supabase-manager.backup-root=$backup_root" --label "org.supabase-manager.backup-key-file=$backup_key" \
  --label "org.supabase-manager.node-mode=$mode" --label "org.supabase-manager.node-image=$image" \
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

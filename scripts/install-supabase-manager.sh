#!/usr/bin/env bash
set -euo pipefail

REPOSITORY_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
ENVIRONMENT_FILE="$REPOSITORY_ROOT/deploy/.env"
PUBLIC_ORIGIN=""
CERTIFICATE_FILE=""
CERTIFICATE_KEY_FILE=""
PROJECT_ROOT=""
REQUESTED_MODE=""
REQUESTED_SOCIAL_ORIGIN=""
SOCIAL_GATEWAY_ORIGIN=""
REQUESTED_SERVICES=""
REQUESTED_ENDPOINT=""
REQUESTED_BUCKET=""
REQUESTED_REGION=""
BACKUP_ROOT=""
BACKUP_KEY_FILE=""
COMPOSE_FILES=(-f "$REPOSITORY_ROOT/deploy/docker-compose.yml")
NON_INTERACTIVE=false
FORCE=false
TEST_MODE=${SUPABASE_MANAGER_TEST_SKIP_HOST_CHECKS:-0}

usage() {
  cat <<'EOF'
Usage: sudo ./scripts/install-supabase-manager.sh [options]

Install or upgrade Supabase Manager, its private Provisioner, and the managed
Nginx proxy agent on Ubuntu. Existing valid secrets and server data are kept.

Options:
  --non-interactive               Require all configuration values as flags.
  --mode standalone|cluster       Choose edition. Interactive first installs prompt (default standalone).
                                  Upgrades keep the saved mode unless changed with --force.
  --social-origin URL             Optional separate HTTPS login origin. Cluster mode requires HA_SOCIAL_* settings.
  --public-origin URL             Public Manager URL, such as https://manager.example.com.
  --certificate-file PATH         Cloudflare Origin Certificate PEM path.
  --certificate-key-file PATH     Cloudflare Origin Certificate private-key path.
  --project-root ABSOLUTE_PATH    Host directory for Supabase server data.
  --backup-root ABSOLUTE_PATH     Opt into local PostgreSQL backups in an existing private directory.
  --backup-key-file ABSOLUTE_PATH Dedicated private key file containing 64 hex digits.
  --force                         Replace conflicting explicit non-secret settings.
  --help-native-ha     Show optional three-seat Patroni commands and flags.
  --help                          Show this help text.
EOF
}

native_ha_usage() {
  cat <<'HELP'
Native three-seat HA compatibility (separate from K3s V3)
For a new native HA deployment, set SBI_NATIVE_HA=1 in deploy/.env and use
--mode cluster. Existing native HA records are recognized automatically.
K3s V3 and remote Docker nodes do not require this option.

  --ha-app-services LIST          Cluster only. Choose auth,storage,supavisor (comma-separated)
                                  or off. Applies to new private app replicas.
  --ha-storage-s3-endpoint URL    Shared HTTPS endpoint without a path, e.g. https://s3.internal.
  --ha-storage-s3-bucket NAME     Shared bucket. Configure credentials only on Agents.
  --ha-storage-s3-region REGION   Shared region. Storage requires all three S3 settings.
HELP
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

require_value() {
  local option=$1
  local value=${2:-}
  [[ -n "$value" ]] || die "$option requires a value"
}

while (($# > 0)); do
  case "$1" in
    --non-interactive) NON_INTERACTIVE=true ;;
    --mode)
      [[ -z "$REQUESTED_MODE" ]] || die "--mode may only be specified once"
      shift
      require_value --mode "${1:-}"
      case "$1" in
        standalone|cluster) REQUESTED_MODE=$1 ;;
        *) die "--mode must be standalone or cluster" ;;
      esac
      ;;
    --ha-app-services|--ha-storage-s3-endpoint|--ha-storage-s3-bucket|--ha-storage-s3-region)
      case "$1" in
        --ha-app-services) field=REQUESTED_SERVICES ;;
        --ha-storage-s3-endpoint) field=REQUESTED_ENDPOINT ;;
        --ha-storage-s3-bucket) field=REQUESTED_BUCKET ;;
        --ha-storage-s3-region) field=REQUESTED_REGION ;;
      esac
      [[ -z "${!field}" ]] || die "$1 may only be specified once"
      require_value "$1" "${2:-}"
      printf -v "$field" '%s' "$2"
      shift
      ;;
    --social-origin) shift; require_value --social-origin "${1:-}"; REQUESTED_SOCIAL_ORIGIN=$1 ;;
    --public-origin) shift; require_value --public-origin "${1:-}"; PUBLIC_ORIGIN=$1 ;;
    --certificate-file) shift; require_value --certificate-file "${1:-}"; CERTIFICATE_FILE=$1 ;;
    --certificate-key-file) shift; require_value --certificate-key-file "${1:-}"; CERTIFICATE_KEY_FILE=$1 ;;
    --project-root) shift; require_value --project-root "${1:-}"; PROJECT_ROOT=$1 ;;
    --backup-root) shift; require_value --backup-root "${1:-}"; BACKUP_ROOT=$1 ;;
    --backup-key-file) shift; require_value --backup-key-file "${1:-}"; BACKUP_KEY_FILE=$1 ;;
    --force) FORCE=true ;;
    --help-native-ha) native_ha_usage; exit 0 ;;
    --help) usage; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
  shift
done

read_env_value() {
  local key=$1
  local file=${2:-$ENVIRONMENT_FILE}
  [[ -f "$file" ]] || return 0
  sed -n "s/^${key}=//p" "$file" | tail -n 1
}

is_placeholder() {
  local value=${1:-}
  [[ -z "$value" || "$value" == *replace-with* ]]
}

is_valid_origin() {
  [[ "$1" =~ ^https?://[^[:space:]/]+([/][^[:space:]]*)?$ ]]
}

detected_origin() {
  local address
  address=$(hostname -I 2>/dev/null | awk '{print $1}')
  if [[ -n "$address" ]]; then
    printf 'http://%s:8080' "$address"
  else
    printf 'http://localhost:8080'
  fi
}

prompt_value() {
  local label=$1
  local current=$2
  local answer
  read -r -p "$label [$current]: " answer
  printf '%s' "${answer:-$current}"
}

check_host() {
  if [[ "$TEST_MODE" == 1 ]]; then
    return 0
  fi
  [[ ${EUID} -eq 0 ]] || die "run this installer with sudo"
  [[ -f /etc/os-release ]] || die "Ubuntu is required"
  . /etc/os-release
  [[ ${ID:-} == ubuntu ]] || die "Ubuntu is required"
  command -v systemctl >/dev/null || die "systemd is required"
  systemctl --version >/dev/null || die "systemd is required"
}

install_prerequisites() {
  if [[ "$TEST_MODE" == 1 ]]; then
    return 0
  fi
  local -a packages=()
  command -v docker >/dev/null || packages+=(docker.io)
  command -v nginx >/dev/null || packages+=(nginx)
  command -v openssl >/dev/null || packages+=(openssl)
  if ! docker compose version >/dev/null 2>&1; then
    if apt-cache show docker-compose-v2 >/dev/null 2>&1; then
      packages+=(docker-compose-v2)
    elif apt-cache show docker-compose-plugin >/dev/null 2>&1; then
      packages+=(docker-compose-plugin)
    else
      die "Docker Compose v2 is unavailable from configured apt repositories"
    fi
  fi
  if ((${#packages[@]} > 0)); then
    apt-get update
    apt-get install -y "${packages[@]}"
  fi
  command -v docker >/dev/null || die "Docker installation failed"
  docker compose version >/dev/null || die "Docker Compose v2 installation failed"
  command -v nginx >/dev/null || die "Nginx installation failed"
  command -v openssl >/dev/null || die "OpenSSL installation failed"
  if systemctl list-unit-files docker.service --no-legend 2>/dev/null | grep -q '^docker\.service'; then
    systemctl enable --now docker.service
  fi
  docker info >/dev/null || die "Docker daemon is unavailable"
}

choose_value() {
  local key=$1
  local requested=$2
  local fallback=$3
  local existing
  existing=$(read_env_value "$key")
  if [[ -n "$requested" ]]; then
    if [[ -n "$existing" && "$existing" != "$requested" && "$FORCE" != true ]]; then
      die "$key already has a different value; rerun with --force to replace it"
    fi
    printf '%s' "$requested"
  elif [[ -n "$existing" ]]; then
    printf '%s' "$existing"
  else
    printf '%s' "$fallback"
  fi
}

resolve_manager_mode() {
  if [[ ! -f "$ENVIRONMENT_FILE" && -z "$REQUESTED_MODE" && "$NON_INTERACTIVE" == false ]]; then
    printf '%s\n' 'Manager edition' '  1) Standalone - single-server projects'       '  2) Cluster - single-server and cluster projects, server pool and optional scaling' >&2
    case "$(prompt_value 'Select edition' 1)" in
      1|standalone) REQUESTED_MODE=standalone ;;
      2|cluster) REQUESTED_MODE=cluster ;;
      *) die "Choose 1 (standalone) or 2 (cluster)" ;;
    esac
  fi
  # A missing key is an older standalone install. Never let duplicate or
  # malformed declarations silently change the topology on upgrade.
  if [[ -f "$ENVIRONMENT_FILE" ]] && ! awk '
    /^[[:space:]]*(export[[:space:]]+)?MANAGER_MODE[[:space:]]*([=:]|$)/ {
      if (++count > 1 || $0 !~ /^MANAGER_MODE=(standalone|cluster)$/) exit 1
    }
  ' "$ENVIRONMENT_FILE"; then
    die "deploy/.env must contain at most one MANAGER_MODE=standalone or MANAGER_MODE=cluster"
  fi
  if [[ -f "$ENVIRONMENT_FILE" && "$REQUESTED_MODE" == cluster && "$FORCE" != true && -z "$(read_env_value MANAGER_MODE)" ]]; then
    die "MANAGER_MODE already has a different value (legacy standalone). Rerun with --force to switch"
  fi
  MANAGER_MODE=$(choose_value MANAGER_MODE "$REQUESTED_MODE" standalone)
  # Compose gives inherited shell variables priority over --env-file.
  export MANAGER_MODE
}

valid_storage_dns() {
  local name=$1 part
  local -a labels
  [[ -n "$name" && ${#name} -le 253 && "$name" != localhost && "$name" != *.localhost &&
     "$name" != .* && "$name" != *. && "$name" != *..* &&
     ! "$name" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  IFS=. read -r -a labels <<<"$name"
  for part in "${labels[@]}"; do
    [[ "$part" =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || return 1
  done
}

resolve_ha_services() {
  local LC_ALL=C selected seen=, service host port
  local -a services
  # Compose gives exported variables precedence even when an env file is specified.
  export HA_APP_SERVICES="" HA_STORAGE_S3_ENDPOINT="" HA_STORAGE_S3_BUCKET="" HA_STORAGE_S3_REGION=""
  if [[ "$MANAGER_MODE" != cluster ]]; then
    [[ -z "$REQUESTED_SERVICES$REQUESTED_ENDPOINT$REQUESTED_BUCKET$REQUESTED_REGION" ]] ||
      die "HA application options require cluster mode"
    return
  fi
  if [[ -f "$ENVIRONMENT_FILE" ]] && ! awk '
    /^[[:space:]]*(export[[:space:]]+)?(HA_APP_SERVICES|HA_STORAGE_S3_(ENDPOINT|BUCKET|REGION))[[:space:]]*([=:]|$)/ {
      if ($0 !~ /^(HA_APP_SERVICES|HA_STORAGE_S3_(ENDPOINT|BUCKET|REGION))=/ || ++seen[$1] > 1) exit 1
    }
  ' FS='=' "$ENVIRONMENT_FILE"; then
    die "duplicate or malformed HA application settings in deploy/.env"
  fi
  selected=$(choose_value HA_APP_SERVICES "$REQUESTED_SERVICES" "")
  if [[ "$selected" != off && -n "$selected" ]]; then
    [[ "$selected" =~ ^(auth|storage|supavisor)(,(auth|storage|supavisor))*$ ]] ||
      die "invalid --ha-app-services list"
    IFS=, read -r -a services <<<"$selected"
    for service in "${services[@]}"; do
      [[ "$seen" != *",$service,"* ]] || die "duplicate service in --ha-app-services"
      seen+="$service,"
    done
    HA_APP_SERVICES=$selected
  fi
  if [[ "$seen" != *,storage,* ]]; then
    [[ -z "$REQUESTED_ENDPOINT$REQUESTED_BUCKET$REQUESTED_REGION" ]] ||
      die "S3 settings require storage in --ha-app-services"
    return
  fi
  HA_STORAGE_S3_ENDPOINT=$(choose_value HA_STORAGE_S3_ENDPOINT "$REQUESTED_ENDPOINT" "")
  HA_STORAGE_S3_BUCKET=$(choose_value HA_STORAGE_S3_BUCKET "$REQUESTED_BUCKET" "")
  HA_STORAGE_S3_REGION=$(choose_value HA_STORAGE_S3_REGION "$REQUESTED_REGION" "")
  [[ "$HA_STORAGE_S3_ENDPOINT" =~ ^https://([a-z0-9.-]+)(:([1-9][0-9]{0,4}))?$ ]] ||
    die "invalid or missing --ha-storage-s3-endpoint"
  host=${BASH_REMATCH[1]}
  port=${BASH_REMATCH[3]:-443}
  valid_storage_dns "$host" && ((port <= 65535)) || die "invalid --ha-storage-s3-endpoint"
  [[ ${#HA_STORAGE_S3_BUCKET} -ge 3 && ${#HA_STORAGE_S3_BUCKET} -le 63 && "$HA_STORAGE_S3_BUCKET" =~ ^[a-z0-9.-]+$ ]] &&
    valid_storage_dns "$HA_STORAGE_S3_BUCKET" || die "invalid or missing --ha-storage-s3-bucket"
  [[ "$HA_STORAGE_S3_REGION" =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] ||
    die "invalid or missing --ha-storage-s3-region"
}

replace_env_value() {
  local file=$1
  local key=$2
  local value=$3
  local temporary_file="$file.next"
  awk -v key="$key" -v value="$value" '
    index($0, key "=") == 1 {
      if (!seen) print key "=" value
      seen = 1
      next
    }
    { print }
    END { if (!seen) print key "=" value }
  ' "$file" >"$temporary_file"
  chmod 0600 "$temporary_file"
  mv "$temporary_file" "$file"
}

ensure_secret() {
  local file=$1
  local key=$2
  local generator=$3
  local current
  current=$(read_env_value "$key" "$file")
  if is_placeholder "$current"; then
    replace_env_value "$file" "$key" "$($generator)"
  fi
}

# Explicit opt-in. An incomplete quorum configuration must never fall back
# to local grants, including on subsequent installer runs.
resolve_manager_failover() {
  local key value failover quorum=""
  for key in MANAGER_FAILOVER SOCIAL_ETCD_ENDPOINTS SOCIAL_ETCD_TLS_DIR SOCIAL_GRANT_EPOCH; do
    if [[ -f "$ENVIRONMENT_FILE" ]]; then
      awk -v name="$key" '$0 ~ "^[[:space:]]*(export[[:space:]]+)?" name "([=:[:space:]]|$)" {
        if (index($0,name "=")!=1 || ++seen>1) exit 1
      }' "$ENVIRONMENT_FILE" || die "duplicate or malformed $key"
    fi
    value=$(read_env_value "$key")
    export "$key=$value"
    if [[ "$key" != MANAGER_FAILOVER && -n "$value" ]]; then quorum=1; fi
  done
  failover=${MANAGER_FAILOVER:-0}
  [[ "$failover" == 0 || "$failover" == 1 ]] || die "invalid MANAGER_FAILOVER"
  if [[ -n "$quorum" ]]; then
    [[ -n "$SOCIAL_GATEWAY_ORIGIN" ]] || die "grant quorum requires social login"
    [[ "$SOCIAL_GRANT_EPOCH" =~ ^[0-9a-f]{32}$ ]] || die "invalid SOCIAL_GRANT_EPOCH"
    [[ "$SOCIAL_ETCD_TLS_DIR" =~ ^/[A-Za-z0-9_./-]+$ ]] || die "invalid SOCIAL_ETCD_TLS_DIR"
    for key in client.crt client.key server-ca.crt; do
      [[ -s "$SOCIAL_ETCD_TLS_DIR/$key" ]] || die "missing grant quorum TLS file"
    done
    local host='https://[a-z0-9][a-z0-9.-]*:2379'
    [[ "$SOCIAL_ETCD_ENDPOINTS" =~ ^$host,$host,$host$ ]] || die "three HTTPS grant endpoints required"
    local a b c
    IFS=, read -r a b c <<<"$SOCIAL_ETCD_ENDPOINTS"
    [[ "$a" != "$b" && "$b" != "$c" && "$a" != "$c" ]] || die "duplicate grant endpoint"
    COMPOSE_FILES+=(-f "$REPOSITORY_ROOT/deploy/docker-compose.grant-quorum.yml")
  fi
  if [[ "$failover" == 1 ]]; then
    COMPOSE_FILES+=(-f "$REPOSITORY_ROOT/deploy/docker-compose.manager-ha.yml")
  fi
}

prepare_environment() {
  local temporary_file
  temporary_file=$(mktemp "$REPOSITORY_ROOT/deploy/.env.XXXXXX")
  trap 'rm -f "$temporary_file" "$temporary_file.next"' RETURN
  if [[ -f "$ENVIRONMENT_FILE" ]]; then
    cp "$ENVIRONMENT_FILE" "$temporary_file"
  else
    cp "$REPOSITORY_ROOT/deploy/.env.example" "$temporary_file"
  fi
  chmod 0600 "$temporary_file"
  ensure_secret "$temporary_file" MASTER_ENCRYPTION_KEY 'openssl rand -base64 32'
  ensure_secret "$temporary_file" PROVISIONER_TOKEN 'openssl rand -hex 32'
  ensure_secret "$temporary_file" NGINX_PROXY_TOKEN 'openssl rand -hex 32'
  replace_env_value "$temporary_file" MANAGER_MODE "$MANAGER_MODE"
  if [[ "$MANAGER_MODE" == cluster && -n "$REQUESTED_SERVICES" ]]; then
    replace_env_value "$temporary_file" HA_APP_SERVICES "$HA_APP_SERVICES"
  fi
  if [[ -n "$HA_STORAGE_S3_ENDPOINT" ]]; then
    replace_env_value "$temporary_file" HA_STORAGE_S3_ENDPOINT "$HA_STORAGE_S3_ENDPOINT"
    replace_env_value "$temporary_file" HA_STORAGE_S3_BUCKET "$HA_STORAGE_S3_BUCKET"
    replace_env_value "$temporary_file" HA_STORAGE_S3_REGION "$HA_STORAGE_S3_REGION"
  fi
  replace_env_value "$temporary_file" PUBLIC_ORIGIN "$PUBLIC_ORIGIN"
  replace_env_value "$temporary_file" SECURE_COOKIES "$([[ "$PUBLIC_ORIGIN" == https://* ]] && printf true || printf false)"
  replace_env_value "$temporary_file" PROJECT_ROOT "$PROJECT_ROOT"
  if [[ -n "$BACKUP_ROOT" ]]; then
    replace_env_value "$temporary_file" DATABASE_BACKUP_ROOT "$BACKUP_ROOT"
    replace_env_value "$temporary_file" DATABASE_BACKUP_KEY_FILE "$BACKUP_KEY_FILE"
  fi
  replace_env_value "$temporary_file" NGINX_PROXY_MODE managed
  replace_env_value "$temporary_file" NGINX_PROXY_SOCKET /run/supabase-manager/nginx-proxy-agent.sock
  replace_env_value "$temporary_file" NGINX_PROXY_SOCKET_DIRECTORY /run/supabase-manager
  mv "$temporary_file" "$ENVIRONMENT_FILE"
  chmod 0600 "$ENVIRONMENT_FILE"
  trap - RETURN
}

resolve_inputs() {
  local previous_origin previous_project_root
  previous_origin=$(read_env_value PUBLIC_ORIGIN)
  previous_project_root=$(read_env_value PROJECT_ROOT)
  if [[ "$NON_INTERACTIVE" == false ]]; then
    PUBLIC_ORIGIN=$(prompt_value 'Manager public origin' "${PUBLIC_ORIGIN:-${previous_origin:-$(detected_origin)}}")
    CERTIFICATE_FILE=$(prompt_value 'Cloudflare Origin Certificate file' "${CERTIFICATE_FILE:-/etc/nginx/ssl/cloudflare-origin.pem}")
    CERTIFICATE_KEY_FILE=$(prompt_value 'Cloudflare Origin Certificate key file' "${CERTIFICATE_KEY_FILE:-/etc/nginx/ssl/cloudflare-origin.key}")
  fi
  PUBLIC_ORIGIN=$(choose_value PUBLIC_ORIGIN "$PUBLIC_ORIGIN" "${previous_origin:-}")
  PROJECT_ROOT=$(choose_value PROJECT_ROOT "$PROJECT_ROOT" "${previous_project_root:-/opt/supabase-manager/projects}")
  is_valid_origin "$PUBLIC_ORIGIN" || die "--public-origin must be an absolute http:// or https:// URL"
  [[ "$PROJECT_ROOT" == /* ]] || die "--project-root must be an absolute path"
  [[ -n "$CERTIFICATE_FILE" && -n "$CERTIFICATE_KEY_FILE" ]] || die "certificate file and key file are required"
  [[ -f "$CERTIFICATE_FILE" ]] || die "certificate file not found: $CERTIFICATE_FILE"
  [[ -f "$CERTIFICATE_KEY_FILE" ]] || die "certificate key file not found: $CERTIFICATE_KEY_FILE"
}

resolve_backups() {
  BACKUP_ROOT=$(choose_value DATABASE_BACKUP_ROOT "$BACKUP_ROOT" "")
  BACKUP_KEY_FILE=$(choose_value DATABASE_BACKUP_KEY_FILE "$BACKUP_KEY_FILE" "")
  [[ -n "$BACKUP_ROOT$BACKUP_KEY_FILE" ]] || return 0
  local path resolved project_dir
  for path in "$BACKUP_ROOT" "$BACKUP_KEY_FILE"; do
    [[ "$path" =~ ^/[a-zA-Z0-9_./-]+$ && ! -L "$path" ]] || die "set both --backup-root and --backup-key-file to clean absolute paths"
    resolved=$(realpath "$path") || die "missing backup repository or key"
    [[ "$resolved" == "$path" ]] || die "backup mounts must not contain symlinks or path traversal"
  done
  project_dir=$(realpath "$PROJECT_ROOT")
  [[ -d "$BACKUP_ROOT" && -f "$BACKUP_KEY_FILE" && "$BACKUP_ROOT/" != "$project_dir/"* &&
     "$project_dir/" != "$BACKUP_ROOT/"* && "$BACKUP_KEY_FILE" != "$project_dir/"* &&
     "$BACKUP_KEY_FILE" != "$BACKUP_ROOT/"* && "$BACKUP_KEY_FILE" != "$REPOSITORY_ROOT/"* &&
     "$BACKUP_ROOT/" != "$REPOSITORY_ROOT/"* ]] || die "keep backup repository and key separate from each other, the checkout and project data"
  [[ $(LC_ALL=C ls -ld "$BACKUP_ROOT" | cut -c1-10) == drwx------ &&
     $(LC_ALL=C ls -ld "$BACKUP_KEY_FILE" | cut -c1-10) == -rw------- ]] || die "backup directory and key require modes 0700 and 0600"
  LC_ALL=C awk 'NR != 1 || length != 64 || /[^0-9a-fA-F]/ || /^0+$/ { exit 1 } END { if (NR != 1) exit 1 }' "$BACKUP_KEY_FILE" || die "invalid database backup key"
  export DATABASE_BACKUP_ROOT="$BACKUP_ROOT" DATABASE_BACKUP_KEY_FILE="$BACKUP_KEY_FILE" PROJECT_ROOT
  COMPOSE_FILES+=(-f "$REPOSITORY_ROOT/deploy/docker-compose.backups.yml")
}

install_agent() {
  SBI_LOCAL_AUTH_SOCKET=1 \
  NGINX_PROJECT_OAUTH_PORT="$PROJECT_OAUTH_PORT" \
  NGINX_CERTIFICATE_FILE="$CERTIFICATE_FILE" \
  NGINX_CERTIFICATE_KEY_FILE="$CERTIFICATE_KEY_FILE" \
  "$REPOSITORY_ROOT/scripts/install-nginx-proxy-agent.sh" "$ENVIRONMENT_FILE"
}

verify_deployment() {
  systemctl is-active --quiet supabase-manager-nginx-proxy-agent.service
  if [[ "$TEST_MODE" != 1 ]]; then
    test -S /run/supabase-manager/nginx-proxy-agent.sock
  fi
  nginx -t
  docker compose "${COMPOSE_FILES[@]}" --env-file "$ENVIRONMENT_FILE" ps --status running
}

main() {
  check_host
  resolve_manager_mode
  resolve_ha_services
  install_prerequisites
  resolve_inputs
  mkdir -p "$PROJECT_ROOT"
  resolve_backups
  PROJECT_OAUTH_PORT=""
  if [[ -n "$REQUESTED_SOCIAL_ORIGIN" || -n "$(read_env_value SOCIAL_GATEWAY_ORIGIN)" ]]; then
    source "$REPOSITORY_ROOT/scripts/social-gateway-install.sh"
    resolve_social_gateway
  elif [[ "$MANAGER_MODE" == standalone ]]; then
    SOCIAL_GATEWAY_PORT=$(read_env_value SOCIAL_GATEWAY_PORT)
    SOCIAL_GATEWAY_PORT=${SOCIAL_GATEWAY_PORT:-18081}
    [[ "$SOCIAL_GATEWAY_PORT" =~ ^[1-9][0-9]{3,4}$ && "$SOCIAL_GATEWAY_PORT" -le 65535 && "$SOCIAL_GATEWAY_PORT" != "$(read_env_value MANAGER_PORT)" ]] || die "invalid SOCIAL_GATEWAY_PORT"
    PROJECT_OAUTH_PORT=$SOCIAL_GATEWAY_PORT
    export SOCIAL_GATEWAY_PORT
    COMPOSE_FILES+=(-f "$REPOSITORY_ROOT/deploy/docker-compose.social.yml")
  fi
  resolve_manager_failover
  prepare_environment
  COMPOSE_FILES+=(-f "$REPOSITORY_ROOT/deploy/docker-compose.auth-admin.yml")
  if [[ "$TEST_MODE" != 1 ]]; then
    install -d -m 0750 -o root -g 10001 /var/lib/sbi-auth
  fi
  # Activate project routes only once Compose owns the loopback port.
  if [[ -z "$PROJECT_OAUTH_PORT" ]]; then
    install_agent
  elif [[ "$TEST_MODE" != 1 ]]; then
    install -d -m 0750 /run/supabase-manager
  fi
  if [[ -n "$SOCIAL_GATEWAY_ORIGIN" ]]; then
    deploy_social_gateway
  else
    docker compose "${COMPOSE_FILES[@]}" --env-file "$ENVIRONMENT_FILE" up -d --build --wait
  fi
  if [[ -n "$PROJECT_OAUTH_PORT" ]]; then install_agent; fi
  verify_deployment
  if [[ "$MANAGER_MODE" == cluster ]]; then
    printf '%s\n' 'Node enrollment requires a trusted HTTPS endpoint for Manager. See docs/operations/managed-nodes.md.'
  fi
  printf 'Manager edition: %s\n' "$MANAGER_MODE"
  printf 'Supabase Manager is ready at %s\n' "$PUBLIC_ORIGIN"
}

main

#!/usr/bin/env bash
set -euo pipefail

unset MANAGER_MODE DATABASE_BACKUP_ROOT DATABASE_BACKUP_KEY_FILE MANAGER_BACKUP_SCHEDULE
unset HA_APP_SERVICES HA_STORAGE_S3_ENDPOINT HA_STORAGE_S3_BUCKET HA_STORAGE_S3_REGION
REPOSITORY_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
TEMPORARY_DIRECTORY=$(mktemp -d)
trap 'rm -rf "$TEMPORARY_DIRECTORY"' EXIT

file_mode() {
  if stat -c '%a' "$1" >/dev/null 2>&1; then
    stat -c '%a' "$1"
  else
    stat -f '%Lp' "$1"
  fi
}

TEST_REPOSITORY="$TEMPORARY_DIRECTORY/repository"
TEST_BIN="$TEMPORARY_DIRECTORY/bin"
TEST_LOG="$TEMPORARY_DIRECTORY/commands.log"
mkdir -p "$TEST_REPOSITORY/deploy" "$TEST_REPOSITORY/scripts" "$TEST_BIN"
cp "$REPOSITORY_ROOT/deploy/.env.example" "$TEST_REPOSITORY/deploy/.env.example"
cp "$REPOSITORY_ROOT/deploy/docker-compose.yml" "$TEST_REPOSITORY/deploy/docker-compose.yml"
cp "$REPOSITORY_ROOT/deploy/docker-compose.auth-admin.yml" "$TEST_REPOSITORY/deploy/docker-compose.auth-admin.yml"
cp "$REPOSITORY_ROOT/deploy/docker-compose.social.yml" "$TEST_REPOSITORY/deploy/docker-compose.social.yml"
cp "$REPOSITORY_ROOT/deploy/docker-compose.backups.yml" "$TEST_REPOSITORY/deploy/docker-compose.backups.yml"
cp "$REPOSITORY_ROOT/scripts/install-supabase-manager.sh" "$TEST_REPOSITORY/scripts/install-supabase-manager.sh"

cat >"$TEST_REPOSITORY/scripts/install-nginx-proxy-agent.sh" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
test "$NGINX_CERTIFICATE_FILE" = "$SUPABASE_MANAGER_TEST_CERT"
test "$NGINX_CERTIFICATE_KEY_FILE" = "$SUPABASE_MANAGER_TEST_KEY"
printf 'project-oauth %s\n' "$NGINX_PROJECT_OAUTH_PORT" >>"$SUPABASE_MANAGER_TEST_LOG"
printf 'agent %s\n' "$*" >>"$SUPABASE_MANAGER_TEST_LOG"
SCRIPT
chmod 0755 "$TEST_REPOSITORY/scripts/install-nginx-proxy-agent.sh"

HELP_OUTPUT=$(bash "$TEST_REPOSITORY/scripts/install-supabase-manager.sh" --help)
printf '%s\n' "$HELP_OUTPUT" | grep -F -- 'Existing valid secrets and server data are kept.'
printf '%s\n' "$HELP_OUTPUT" | grep -F -- '--project-root ABSOLUTE_PATH    Host directory for Supabase server data.'
printf '%s\n' "$HELP_OUTPUT" | grep -F -- '--mode standalone|cluster'
[[ "$HELP_OUTPUT" != *"--ha-app-services LIST"* && "$HELP_OUTPUT" == *"--help-native-ha"* ]]
bash "$TEST_REPOSITORY/scripts/install-supabase-manager.sh" --help-native-ha | grep -F -- '--ha-app-services LIST'

cat >"$TEST_BIN/docker" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
# Compose prioritizes the process environment over --env-file.
test "$MANAGER_MODE" = "$(sed -n 's/^MANAGER_MODE=//p' "$SUPABASE_MANAGER_TEST_ENV_FILE")"
if [[ "$MANAGER_MODE" == cluster ]]; then
  test "$HA_APP_SERVICES" = "$(sed -n 's/^HA_APP_SERVICES=//p' "$SUPABASE_MANAGER_TEST_ENV_FILE")"
else
  test -z "$HA_APP_SERVICES"
fi
for key in HA_STORAGE_S3_ENDPOINT HA_STORAGE_S3_BUCKET HA_STORAGE_S3_REGION; do
  if [[ ",$HA_APP_SERVICES," == *,storage,* ]]; then
    test "${!key}" = "$(sed -n "s/^$key=//p" "$SUPABASE_MANAGER_TEST_ENV_FILE")"
  else
    test -z "${!key}"
  fi
done
printf 'docker %s\n' "$*" >>"$SUPABASE_MANAGER_TEST_LOG"
SCRIPT
chmod 0755 "$TEST_BIN/docker"

cat >"$TEST_BIN/systemctl" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
printf 'systemctl %s\n' "$*" >>"$SUPABASE_MANAGER_TEST_LOG"
SCRIPT
chmod 0755 "$TEST_BIN/systemctl"

cat >"$TEST_BIN/nginx" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
printf 'nginx %s\n' "$*" >>"$SUPABASE_MANAGER_TEST_LOG"
SCRIPT
chmod 0755 "$TEST_BIN/nginx"

CERTIFICATE_FILE="$TEMPORARY_DIRECTORY/origin.pem"
CERTIFICATE_KEY_FILE="$TEMPORARY_DIRECTORY/origin.key"
touch "$CERTIFICATE_FILE" "$CERTIFICATE_KEY_FILE"
export SUPABASE_MANAGER_TEST_CERT="$CERTIFICATE_FILE"
export SUPABASE_MANAGER_TEST_KEY="$CERTIFICATE_KEY_FILE"
ENVIRONMENT_FILE="$TEST_REPOSITORY/deploy/.env"
export SUPABASE_MANAGER_TEST_ENV_FILE="$ENVIRONMENT_FILE"

run_test_installer() {
  PATH="$TEST_BIN:$PATH" \
  SUPABASE_MANAGER_TEST_LOG="$TEST_LOG" \
  SUPABASE_MANAGER_TEST_SKIP_HOST_CHECKS=1 \
  bash "$TEST_REPOSITORY/scripts/install-supabase-manager.sh" \
    --non-interactive \
    --public-origin https://manager.example.test \
    --certificate-file "$CERTIFICATE_FILE" \
    --certificate-key-file "$CERTIFICATE_KEY_FILE" "$@"
}

assert_compose_mode() {
  docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" --env-file "$ENVIRONMENT_FILE" config \
    | awk -v expected="$1" '
      /^  [^ ]+:$/ { service = $1 }
      $1 == "MANAGER_MODE:" { count++; if (service != "manager:" || $2 != expected) bad = 1 }
      END { exit bad || count != 1 }
    '
}

# Exercise the first-install menu with the same isolated Docker and agent stubs.
for choice in 1 2; do
  printf '%s\n\n\n\n' "$choice" | PATH="$TEST_BIN:$PATH"     SUPABASE_MANAGER_TEST_LOG="$TEMPORARY_DIRECTORY/menu.log"     SUPABASE_MANAGER_TEST_SKIP_HOST_CHECKS=1     bash "$TEST_REPOSITORY/scripts/install-supabase-manager.sh"       --public-origin https://manager.example.test --project-root "$TEMPORARY_DIRECTORY/menu-projects"       --certificate-file "$CERTIFICATE_FILE" --certificate-key-file "$CERTIFICATE_KEY_FILE"
  expected=standalone
  if [[ "$choice" == 2 ]]; then expected=cluster; fi
  grep -qx "MANAGER_MODE=$expected" "$ENVIRONMENT_FILE"
  mv "$ENVIRONMENT_FILE" "$TEMPORARY_DIRECTORY/menu-$choice.env"
done

MANAGER_MODE=cluster run_test_installer --project-root "$TEMPORARY_DIRECTORY/projects"
test -f "$ENVIRONMENT_FILE"
test "$(file_mode "$ENVIRONMENT_FILE")" = 600
grep -qx 'MANAGER_MODE=standalone' "$ENVIRONMENT_FILE"
assert_compose_mode standalone
grep -Eq '^MASTER_ENCRYPTION_KEY=.{32,}$' "$ENVIRONMENT_FILE"
grep -Eq '^PROVISIONER_TOKEN=.{32,}$' "$ENVIRONMENT_FILE"
grep -Eq '^NGINX_PROXY_TOKEN=.{32,}$' "$ENVIRONMENT_FILE"
grep -qx 'NGINX_PROXY_MODE=managed' "$ENVIRONMENT_FILE"
grep -qx 'project-oauth 18081' "$TEST_LOG"
grep -q 'docker-compose.social.yml .* up -d --build --wait' "$TEST_LOG"
docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" -f "$TEST_REPOSITORY/deploy/docker-compose.social.yml" -f "$TEST_REPOSITORY/deploy/docker-compose.auth-admin.yml" --env-file "$ENVIRONMENT_FILE" config --format json |
 python3 -c 'import json,sys
services=json.load(sys.stdin)["services"]
assert services["manager"]["environment"]["SBI_LOCAL_AUTH_SOCKET"]=="1"
assert services["manager"]["environment"]["SOCIAL_PROJECT_DOMAINS"]=="1"
assert services["oauth-gateway"]["ports"][0]["host_ip"]=="127.0.0.1"'
grep -q '^agent ' "$TEST_LOG"
grep -q 'docker compose .* up -d --build --wait' "$TEST_LOG"
grep -q 'systemctl is-active --quiet supabase-manager-nginx-proxy-agent.service' "$TEST_LOG"
grep -q 'nginx -t' "$TEST_LOG"
docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" --env-file "$ENVIRONMENT_FILE" config --quiet
docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" --env-file "$ENVIRONMENT_FILE" config \
  | grep -q 'NGINX_PROXY_MODE: managed'
docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" --env-file "$ENVIRONMENT_FILE" config \
  | grep -q 'source: /run/supabase-manager'

services=$(docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" --env-file "$ENVIRONMENT_FILE" config --services | sort)
test "$services" = "$(printf 'manager\nprovisioner')"

# A second install upgrades the control plane without touching an existing Server.
snapshot="$TEMPORARY_DIRECTORY/before"
project="$TEMPORARY_DIRECTORY/projects/bee"
mkdir -p "$project/.manager-runtime/current" "$project/volumes/db/data" "$snapshot"
printf 'services: {}\n' >"$project/.manager-runtime/current/docker-compose.yml"
printf 'existing-server\n' >"$project/.manager-runtime/current/.env"
printf '17\n' >"$project/volumes/db/data/PG_VERSION"
cp -R "$project" "$snapshot/bee"
cp "$ENVIRONMENT_FILE" "$snapshot/manager.env"
run_test_installer
cmp -s "$snapshot/manager.env" "$ENVIRONMENT_FILE"
diff -qr "$snapshot/bee" "$project"
test "$(file_mode "$ENVIRONMENT_FILE")" = 600
test "$(grep -c '^agent ' "$TEST_LOG")" = 2
test "$(grep -c 'docker compose .* up -d --build --wait' "$TEST_LOG")" = 2
if grep -Eq '(^docker (pull|rm) |^docker compose .* (down|pull) |/projects/bee)' "$TEST_LOG"; then
  echo "installer attempted to change an existing Server" >&2
  exit 1
fi

reject_mode() {
  local message=$1
  shift
  cp "$ENVIRONMENT_FILE" "$snapshot/before-rejection.env"
  cp "$TEST_LOG" "$snapshot/before-rejection.log"
  if run_test_installer "$@" >"$snapshot/rejection.log" 2>&1; then
    echo "installer accepted an invalid or conflicting Manager mode" >&2
    exit 1
  fi
  grep -qF -- "$message" "$snapshot/rejection.log"
  cmp -s "$snapshot/before-rejection.env" "$ENVIRONMENT_FILE"
  cmp -s "$snapshot/before-rejection.log" "$TEST_LOG"
}

reject_mode '--mode requires a value' --mode
reject_mode '--mode must be standalone or cluster' --mode ha
reject_mode '--mode must be standalone or cluster' --mode Cluster --force
reject_mode '--mode may only be specified once' --mode standalone --mode standalone
reject_mode '--mode may only be specified once' --mode standalone --mode cluster --force
reject_mode 'MANAGER_MODE already has a different value' --mode cluster
reject_mode 'require cluster mode' --ha-app-services auth
reject_mode 'require cluster mode' --ha-storage-s3-bucket foo --force

# A legacy .env has no recorded mode. Its first upgrade keeps all settings
# and writes the default, even when the calling shell requests cluster.
grep -v '^MANAGER_MODE=' "$snapshot/manager.env" >"$snapshot/legacy.env"
cat "$snapshot/legacy.env" >"$ENVIRONMENT_FILE"
assert_compose_mode standalone
reject_mode 'MANAGER_MODE already has a different value' --mode cluster
MANAGER_MODE=cluster run_test_installer
grep -qx 'MANAGER_MODE=standalone' "$ENVIRONMENT_FILE"
grep -v '^MANAGER_MODE=' "$ENVIRONMENT_FILE" | cmp -s "$snapshot/legacy.env" -
run_test_installer --force --mode cluster
grep -qx 'MANAGER_MODE=cluster' "$ENVIRONMENT_FILE"
assert_compose_mode cluster
cp "$ENVIRONMENT_FILE" "$snapshot/cluster.env"
MANAGER_MODE=standalone run_test_installer
cmp -s "$snapshot/cluster.env" "$ENVIRONMENT_FILE"
reject_mode 'MANAGER_MODE already has a different value' --mode standalone
run_test_installer --mode standalone --force
grep -qx 'MANAGER_MODE=standalone' "$ENVIRONMENT_FILE"
grep -v '^MANAGER_MODE=' "$ENVIRONMENT_FILE" | cmp -s "$snapshot/legacy.env" -
diff -qr "$snapshot/bee" "$project"

# Malformed saved modes must not silently reset an installation to standalone.
printf 'MANAGER_MODE=cluster\n' >>"$ENVIRONMENT_FILE"
reject_mode 'MANAGER_MODE'
cat "$snapshot/legacy.env" >"$ENVIRONMENT_FILE"
printf 'MANAGER_MODE=invalid\n' >>"$ENVIRONMENT_FILE"
reject_mode 'MANAGER_MODE'
mv "$ENVIRONMENT_FILE" "$snapshot/invalid.env"
MANAGER_MODE=standalone run_test_installer --mode cluster --project-root "$TEMPORARY_DIRECTORY/cluster-projects"
grep -qx 'MANAGER_MODE=cluster' "$ENVIRONMENT_FILE"
assert_compose_mode cluster

# Enabling shared storage requires the same non-secret namespace as the Agents.
reject_mode '--ha-app-services requires a value' --ha-app-services
reject_mode 'only be specified once' --ha-app-services auth --ha-app-services storage
reject_mode 'invalid --ha-app-services' --ha-app-services auth,unknown
reject_mode 'duplicate service' --ha-app-services auth,auth
reject_mode 'S3 settings require storage' --ha-app-services supavisor --ha-storage-s3-bucket foo
reject_mode '--ha-storage-s3-endpoint' --ha-app-services storage
for endpoint in http://s3.internal https://s3.internal/path https://s3.internal:0 https://s3.internal:65536 https://localhost https://127.0.0.1 https://user@s3.internal https://s3..internal; do
  reject_mode '--ha-storage-s3-endpoint' --ha-app-services storage --ha-storage-s3-endpoint "$endpoint"
done
shared=(--ha-app-services auth,storage,supavisor --ha-storage-s3-endpoint https://s3.internal:9000)
reject_mode '--ha-storage-s3-bucket' "${shared[@]}" --ha-storage-s3-bucket 'abc..def'
shared+=(--ha-storage-s3-bucket ha-objects)
reject_mode '--ha-storage-s3-region' "${shared[@]}" --ha-storage-s3-region $'us-east-1\nOTHER=value'
run_test_installer "${shared[@]}" --ha-storage-s3-region us-east-1
grep -qx 'HA_APP_SERVICES=auth,storage,supavisor' "$ENVIRONMENT_FILE"
grep -Fxq 'HA_STORAGE_S3_ENDPOINT=https://s3.internal:9000' "$ENVIRONMENT_FILE"
grep -Fxq 'HA_STORAGE_S3_BUCKET=ha-objects' "$ENVIRONMENT_FILE"
grep -Fxq 'HA_STORAGE_S3_REGION=us-east-1' "$ENVIRONMENT_FILE"
docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" --env-file "$ENVIRONMENT_FILE" config --format json |
  python3 -c '
import json, sys
services=json.load(sys.stdin)["services"]
manager=services["manager"]["environment"]
assert manager["HA_APP_SERVICES"]=="auth,storage,supavisor"
assert manager["HA_STORAGE_S3_ENDPOINT"]=="https://s3.internal:9000"
assert manager["HA_STORAGE_S3_BUCKET"]=="ha-objects"
assert manager["HA_STORAGE_S3_REGION"]=="us-east-1"
assert "HA_APP_SERVICES" not in services["provisioner"]["environment"]
assert not any(k.startswith("HA_STORAGE_S3_") for k in services["provisioner"]["environment"])
'
cp "$ENVIRONMENT_FILE" "$snapshot/services.env"
HA_APP_SERVICES=auth HA_STORAGE_S3_BUCKET=other-bucket run_test_installer
cmp -s "$snapshot/services.env" "$ENVIRONMENT_FILE"
reject_mode 'HA_STORAGE_S3_BUCKET already has a different value' --ha-storage-s3-bucket changed
reject_mode 'HA_APP_SERVICES already has a different value' --ha-app-services off
printf 'HA_APP_SERVICES=auth\n' >>"$ENVIRONMENT_FILE"
reject_mode 'duplicate or malformed HA application settings'
cp "$snapshot/services.env" "$ENVIRONMENT_FILE"
run_test_installer --mode standalone --force
run_test_installer --mode cluster --force
cmp -s "$snapshot/services.env" "$ENVIRONMENT_FILE"
run_test_installer --ha-app-services off --force
grep -qx 'HA_APP_SERVICES=' "$ENVIRONMENT_FILE"
run_test_installer --ha-app-services auth,supavisor
grep -qx 'HA_APP_SERVICES=auth,supavisor' "$ENVIRONMENT_FILE"
diff -qr "$snapshot/bee" "$project"

# A repository must be explicitly configured, and only Provisioner may see
# the key mount. Retain the same settings and the same key on upgrade.
! grep -q 'docker-compose.backups.yml' "$TEST_LOG"
private_dir=$(cd "$TEMPORARY_DIRECTORY" && pwd -P)
backup_root="$private_dir/backups"
key_file="$private_dir/backup.key"
mkdir -m 0700 "$backup_root"
openssl rand -hex 32 >"$key_file"
chmod 0600 "$key_file"
reject_mode 'set both' --backup-root "$backup_root"
reject_mode 'keep backup repository' --backup-root "$private_dir/cluster-projects" --backup-key-file "$key_file"
chmod 0644 "$key_file"
reject_mode 'require modes' --backup-root "$backup_root" --backup-key-file "$key_file"
chmod 0600 "$key_file"
printf 'bad-key\n' >"$private_dir/invalid.key"
chmod 0600 "$private_dir/invalid.key"
reject_mode 'invalid database backup key' --backup-root "$backup_root" --backup-key-file "$private_dir/invalid.key"
run_test_installer --backup-root "$backup_root" --backup-key-file "$key_file"
grep -Fxq "DATABASE_BACKUP_ROOT=$backup_root" "$ENVIRONMENT_FILE"
grep -Fxq "DATABASE_BACKUP_KEY_FILE=$key_file" "$ENVIRONMENT_FILE"
schedule='{"projectIds":["sample-id"],"intervalMinutes":1440}'
printf "MANAGER_BACKUP_SCHEDULE='%s'\n" "$schedule" >>"$ENVIRONMENT_FILE"
cp "$ENVIRONMENT_FILE" "$snapshot/backup.env"
run_test_installer
cmp -s "$snapshot/backup.env" "$ENVIRONMENT_FILE"
test "$(grep -c 'docker-compose.backups.yml .* up -d --build --wait' "$TEST_LOG")" = 2
if grep -qFf "$key_file" "$TEST_LOG" "$ENVIRONMENT_FILE"; then exit 1; fi
docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" -f "$TEST_REPOSITORY/deploy/docker-compose.backups.yml" --env-file "$ENVIRONMENT_FILE" config \
  | awk -v key="$key_file" -v root="$backup_root" '
      /^  [^ ]+:$/ { service = $1 }
      $1 == "source:" && ($2 == key || $2 == root) { count++; if (service != "provisioner:") bad = 1 }
      END { exit bad || count != 2 }
    '
docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" -f "$TEST_REPOSITORY/deploy/docker-compose.backups.yml" --env-file "$ENVIRONMENT_FILE" config --format json \
  | python3 -c '
import json, sys
services=json.load(sys.stdin)["services"]
assert services["manager"]["environment"]["MANAGER_BACKUP_SCHEDULE"] == sys.argv[1]
assert "MANAGER_BACKUP_SCHEDULE" not in services["provisioner"]["environment"]
assert "DATABASE_BACKUP_KEY_FILE" not in services["manager"]["environment"]
' "$schedule"
if docker compose -f "$TEST_REPOSITORY/deploy/docker-compose.yml" --env-file "$ENVIRONMENT_FILE" config | grep -q MANAGER_BACKUP_SCHEDULE; then exit 1; fi

MISSING_CERTIFICATE_LOG="$TEMPORARY_DIRECTORY/missing-certificate.log"
if PATH="$TEST_BIN:$PATH" \
  SUPABASE_MANAGER_TEST_LOG="$MISSING_CERTIFICATE_LOG" \
  SUPABASE_MANAGER_TEST_SKIP_HOST_CHECKS=1 \
  bash "$TEST_REPOSITORY/scripts/install-supabase-manager.sh" \
    --non-interactive \
    --public-origin https://manager.example.test \
    --certificate-file "$TEMPORARY_DIRECTORY/missing.pem" \
    --certificate-key-file "$CERTIFICATE_KEY_FILE"; then
  echo "installer accepted a missing certificate" >&2
  exit 1
fi
test ! -e "$MISSING_CERTIFICATE_LOG"

echo "one-command installer smoke test passed"

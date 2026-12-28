#!/usr/bin/env bash
# Exercise the node installer without a Docker daemon or a real host socket.
set -euo pipefail
tmp=$(mktemp -d)
tmp=$(cd "$tmp" && pwd -P)
trap 'rm -rf "$tmp"' EXIT
installer=$(cd "$(dirname "$0")" && pwd)/install-supabase-node.sh
export TRACE="$tmp/commands" PATH="$tmp:$PATH" STATE="$tmp/state" ROOT="$tmp/data"
cat >"$tmp/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
[[ "$DOCKER_HOST" == unix:///var/run/docker.sock && -z "${DOCKER_CONTEXT:-}" ]]
printf '%s\n' "$*" >>"$TRACE"
case "$*" in
  info*) echo linux ;;
  'image inspect'*) echo "${!#}" ;;
  'container inspect'*'range $key, $value := .Config.Labels'*) echo "${LEGACY_LABELS:-}" ;;
  'container ls'*) printf '%s' "${EXISTING:-}" ;;
  'container inspect'*'org.supabase-manager.node-state'*) echo "${OWNER:-$STATE}" ;;
  'container inspect'*'org.supabase-manager.project-root'*) echo "$ROOT" ;;
  'container inspect'*'org.supabase-manager.backup-root'*) echo "${SAVED_BACKUP_ROOT:-}" ;;
  'container inspect'*'org.supabase-manager.backup-key-file'*) echo "${SAVED_BACKUP_KEY:-}" ;;
  'container inspect'*'org.supabase-manager.node-mode'*) echo "${SAVED_MODE:-}" ;;
  'container inspect'*'org.supabase-manager.node-image'*) echo "${SAVED_IMAGE:-}" ;;
  'container inspect'*'org.supabase-manager.nginx-token-file'*) echo "${SAVED_TOKEN_FILE:-}" ;;
  'container inspect'*'org.supabase-manager.runtime-profile'*) echo "${SAVED_PROFILE:-}" ;;
  'container inspect'*'.Config.Image'*) echo legacy-node:v1 ;;
  'container inspect'*) echo "${STATUS:-running:0}" ;;
  'run --rm -i '*)
    read -r secret
    [[ "$secret" == test-invitation && "${FAIL_JOIN:-}" != yes ]]
    ;;
  *'NODE_ACTION=check'*)
    [[ "${FAIL_CHECK:-}" != yes ]] || exit 1
    if [[ "$*" == *DATABASE_BACKUP_ROOT=* && "${OLD_IMAGE:-}" != yes ]]; then echo node-backup-v1-ready; fi ;;
  'run -d '*) echo test-id ;;
  'exec test-id '*) [[ "$*" == *'/run/node/listening'* ]] ;;
esac
DOCKER
chmod +x "$tmp/docker"
common=(--state-dir "$STATE" --image supabase-node:test)
deny() {
  if "$@" >"$tmp/out" 2>&1; then echo 'expected installer failure' >&2; exit 1; fi
}
export DOCKER_CONTEXT=remote DOCKER_HOST=tcp://invalid
deny "$installer" prepare "${common[@]}" --id local --address 10.0.0.1:9443
deny "$installer" join "${common[@]}" --manager http://manager.test
deny "$installer" join "${common[@]}" --manager https://manager.test --token ignored
[[ ! -f "$TRACE" ]]
"$installer" prepare "${common[@]}" --id node-a --address 10.0.0.1:9443
grep -q 'run --rm --network none .*NODE_ACTION=prepare' "$TRACE"
join=("$installer" join "${common[@]}" --project-root "$ROOT" --manager https://manager.test)
EXISTING=old LEGACY_LABELS='org.supabase-manager.ha-writer-ingress on' deny "$installer" start "${common[@]}"
EXISTING=old OWNER=foreign deny "${join[@]}" <<<test-invitation
EXISTING=old FAIL_JOIN=yes deny "${join[@]}" <<<test-invitation
EXISTING=old FAIL_CHECK=yes deny "$installer" start "${common[@]}"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
EXISTING=old "${join[@]}" <<<test-invitation
grep -q '^container stop old' "$TRACE"
grep -q '^container rm old' "$TRACE"
grep -q 'run -d .*--network host.*NODE_ACTION=serve' "$TRACE"
grep -q 'exec test-id .*listening' "$TRACE"
if grep -Fq test-invitation "$TRACE"; then exit 1; fi
if grep -E 'NODE_ACTION=(prepare|join|check)' "$TRACE" | grep -q 'docker.sock'; then exit 1; fi
grep -q "NODE_ACTION=serve" "$TRACE"
: >"$TRACE"
EXISTING=old "$installer" start "${common[@]}"
grep -Fq "$ROOT:/projects:ro" "$TRACE"
grep -Fq "$STATE:/node:ro" "$TRACE"
if grep -q 'NODE_ACTION=join' "$TRACE"; then exit 1; fi
STATUS=restarting:1 deny "$installer" start "${common[@]}" --project-root "$ROOT"
grep -q 'retry start' "$tmp/out"
: >"$TRACE"
EXISTING=old "$installer" stop "${common[@]}"
grep -q '^container stop old' "$TRACE"
if grep -q '^run ' "$TRACE"; then exit 1; fi

# Fresh installations and containers from the read-only release must not
# acquire project write access or a private Nginx mount by default.
: >"$TRACE"
start=("$installer" start --state-dir "$STATE")
EXISTING=old "${start[@]}"
grep -Fq "org.supabase-manager.node-mode=read-only" "$TRACE"
grep -Fq "NODE_ACTION=serve legacy-node:v1" "$TRACE"
grep -Fq "$ROOT:/projects:ro" "$TRACE"
if grep -Eq 'NODE_RUNTIME=enabled|NODE_NGINX_TOKEN_FILE|--cap-add|/run/supabase-manager:' "$TRACE"; then exit 1; fi

secret_file="$tmp/nginx-token"
printf '%s\n' 'node-test-only-generated-value-for-nginx-1234' >"$secret_file"
chmod 600 "$secret_file"
printf 'NGINX_PROXY_TOKEN=should-never-be-used-as-an-agent-secret\n' >"$tmp/manager.env"
printf 'NGINX_PROXY_TOKEN=should-never-be-used-as-an-agent-secret\n' >"$tmp/assignment"
printf 'two-lines-are-not-a-single-token-123456\nsecond-line\n' >"$tmp/multi"
printf 'short\n' >"$tmp/short"
ln -s "$tmp" "$tmp/alias"
: >"$TRACE"
deny "${start[@]}" --runtime --read-only
deny "${start[@]}" --runtime --runtime
deny "${start[@]}" --runtime --runtime-profile unknown
deny "${start[@]}" --runtime --nginx-token plaintext
deny "${start[@]}" --read-only --nginx-token-file "$secret_file" --project-root "$ROOT"
for path in / /etc /etc/nginx /var/lib/docker /run/supabase-manager "$STATE" "$STATE/data" "$tmp" "$tmp/../bad" "$tmp/alias/data"; do
  deny "${start[@]}" --runtime --project-root "$path"
done
for token_path in plaintext "$tmp/not-found" "$tmp/manager.env" "$tmp/assignment" "$tmp/short" "$tmp/multi" "$tmp/alias/nginx-token"; do
  deny "${start[@]}" --runtime --project-root "$ROOT" --nginx-token-file "$token_path"
done
EXISTING=old SAVED_MODE=runtime deny "${start[@]}" --project-root "$tmp/new-data"
EXISTING=old deny "${start[@]}" --runtime --project-root "$tmp/new-data"
EXISTING=old SAVED_MODE=unexpected deny "${start[@]}"
EXISTING=old SAVED_MODE=runtime SAVED_TOKEN_FILE="$tmp/not-found" deny "${start[@]}"
if grep -Eq 'container (stop|rm)|^run ' "$TRACE"; then exit 1; fi
[[ ! -d "$tmp/new-data" ]]

mkdir -m 700 "$tmp/backup"
printf '%064d' 1 >"$tmp/backup-key"
chmod 600 "$tmp/backup-key"
deny "${start[@]}" --runtime --backup-root "$tmp/backup"
deny "${start[@]}" --read-only --backup-root "$tmp/backup" --backup-key-file "$tmp/backup-key"
deny "${start[@]}" --runtime --backup-root "$ROOT" --backup-key-file "$tmp/backup-key"

OLD_IMAGE=yes deny "${start[@]}" --runtime --project-root "$ROOT" --backup-root "$tmp/backup" --backup-key-file "$tmp/backup-key"
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_BACKUP_ROOT="$tmp/backup" SAVED_BACKUP_KEY="$tmp/backup-key" "${start[@]}"
grep 'NODE_ACTION=serve' "$TRACE" | grep -F "source=$tmp/backup,target=/node-backups" >/dev/null

# Only an explicit request enables project writes. The Agent sees the same
# paths as the host Docker daemon. Check gets no sockets or network access.
: >"$TRACE"
"${join[@]}" --runtime --runtime-profile upstream --nginx-token-file "$secret_file" --backup-root "$tmp/backup" --backup-key-file "$tmp/backup-key" <<<test-invitation
check=$(grep 'NODE_ACTION=check' "$TRACE")
serve=$(grep 'NODE_ACTION=serve' "$TRACE")
for command in "$check" "$serve"; do
  for expected in "source=$tmp/backup,target=/node-backups" "source=$tmp/backup-key,target=/node-backup-key,readonly" 'NODE_RUNTIME=enabled'  "NODE_PROJECT_ROOT=$ROOT" "$ROOT:$ROOT:rw" "$STATE:/node:ro" \
    '--tmpfs /tmp:' '--cap-add DAC_OVERRIDE' '--cap-add FOWNER' 'SUPABASE_RUNTIME_PROFILE=upstream' \
    'PROVISIONER_IMAGE_REF=supabase-node:test' "$secret_file:/node-nginx-token:ro" 'NODE_NGINX_TOKEN_FILE=/node-nginx-token'; do
    [[ "$command" == *"$expected"* ]] || { echo "missing $expected" >&2; exit 1; }
  done
done
[[ "$check" == *"--network none"* && "$check" != *"docker.sock"* && "$check" != *"/run/supabase-manager:"* ]]
[[ "$serve" == *"/run/supabase-manager:/run/supabase-manager:ro"* && "$serve" == *"org.supabase-manager.node-mode=runtime"* ]]
[[ "$serve" == *"org.supabase-manager.node-image=supabase-node:test"* && "$serve" == *"org.supabase-manager.nginx-token-file=$secret_file"* ]]
if grep -Eq 'node-test-only-generated-value|test-invitation|NGINX_PROXY_TOKEN=' "$TRACE"; then exit 1; fi
if grep 'NODE_ACTION=join' "$TRACE" | grep -Eq 'nginx-token|NODE_RUNTIME|docker.sock'; then exit 1; fi

# A fresh, runtime-only Agent can operate without a managed TLS integration.
: >"$TRACE"
SUPABASE_RUNTIME_PROFILE=compact "${start[@]}" --runtime --project-root "$ROOT"
grep -Fq 'SUPABASE_RUNTIME_PROFILE=compact' "$TRACE"
if grep -Eq 'NODE_NGINX_TOKEN_FILE|/run/supabase-manager:' "$TRACE"; then exit 1; fi

# Omitted settings survive restart and certificate rotation. An explicit
# downgrade clears both the writable bind and the Nginx credential.
export EXISTING=old SAVED_MODE=runtime SAVED_IMAGE=registry.test:5000/agent:v2 SAVED_PROFILE=upstream SAVED_TOKEN_FILE="$secret_file"
for action in start join; do
  : >"$TRACE"
  args=("$installer" "$action" --state-dir "$STATE")
  if [[ "$action" == join ]]; then args+=(--manager https://manager.test); fi
  "${args[@]}" <<<test-invitation
  grep -Fq "NODE_ACTION=serve $SAVED_IMAGE" "$TRACE"
  grep -Fq "PROVISIONER_IMAGE_REF=$SAVED_IMAGE" "$TRACE"
  grep -Fq "NODE_RUNTIME=enabled" "$TRACE"
  grep -Fq "SUPABASE_RUNTIME_PROFILE=upstream" "$TRACE"
  grep -Fq "$ROOT:$ROOT:rw" "$TRACE"
  grep -Fq "$secret_file:/node-nginx-token:ro" "$TRACE"
  if grep -Eq 'node-test-only-generated-value|test-invitation' "$TRACE"; then exit 1; fi
done
: >"$TRACE"
FAIL_CHECK=yes deny "${start[@]}"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
: >"$TRACE"
"${start[@]}" --read-only
grep -Fq 'org.supabase-manager.node-mode=read-only' "$TRACE"
grep -Fq "$ROOT:/projects:ro" "$TRACE"
if grep -Eq "NODE_RUNTIME=enabled|NODE_NGINX_TOKEN_FILE|--cap-add|/run/supabase-manager:|$ROOT:$ROOT:rw|$secret_file" "$TRACE"; then exit 1; fi

deny "${start[@]}" --ha-etcd-image off
deny "$installer" k3s --help
deny "$installer" prepare-next-term

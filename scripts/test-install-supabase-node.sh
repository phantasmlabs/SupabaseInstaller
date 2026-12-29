#!/usr/bin/env bash
# Exercise the node installer without a Docker daemon or a real host socket.
set -euo pipefail
tmp=$(mktemp -d)
tmp=$(cd "$tmp" && pwd -P)
trap 'rm -rf "$tmp"' EXIT
installer=$(cd "$(dirname "$0")" && pwd)/install-supabase-node.sh
help=$(bash "$installer" --help)
[[ "$help" == *"k3s ACTION"* && "$help" == *"--help-native-ha"* && "$help" != *"--ha-primary-image"* ]]
native=$(bash "$installer" --help-native-ha)
[[ "$native" == *"--ha-primary-image"* && "$native" == *"prepare-next-term"* ]]
export TRACE="$tmp/commands" PATH="$tmp:$PATH" STATE="$tmp/state" ROOT="$tmp/data"
cat >"$tmp/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
[[ "$DOCKER_HOST" == unix:///var/run/docker.sock && -z "${DOCKER_CONTEXT:-}" ]]
printf '%s\n' "$*" >>"$TRACE"
case "$*" in
  info*) echo linux ;;
  'image inspect'*) echo "${!#}" ;;
  'container inspect'*'org.supabase-manager.ha-standby-image'*) echo "${SAVED_STANDBY:-}" ;;
  'container inspect'*'org.supabase-manager.ha-read-replicas'*) echo "${SAVED_READ_REPLICAS:-}" ;;
  'container inspect'*'org.supabase-manager.ha-app-logs'*) echo "${SAVED_APP_LOGS:-}" ;;
  'container inspect'*'org.supabase-manager.ha-storage-env-file'*) echo "${SAVED_STORAGE_FILE:-}" ;;
  'container inspect'*'org.supabase-manager.ha-apps'*) echo "${SAVED_APPS:-}" ;;
  'container inspect'*'org.supabase-manager.ha-writer-ingress'*) echo "${SAVED_INGRESS:-}" ;;
  'container inspect'*'org.supabase-manager.ha-writer-grant-dir'*) echo "${SAVED_GRANT_DIR:-}" ;;
  'container inspect'*'org.supabase-manager.ha-takeover-dir'*) echo "${SAVED_TAKEOVER_DIR:-}" ;;
  'container inspect'*'org.supabase-manager.ha-singleton-gates'*) echo "${SAVED_SINGLETON_GATES:-}" ;;
  'container inspect'*'org.supabase-manager.ha-s3-gate'*) echo "${SAVED_S3_GATE:-}" ;;
  'container inspect'*'org.supabase-manager.ha-writer-gates'*) echo "${SAVED_GATES:-}" ;;
  'container inspect'*'org.supabase-manager.ha-writer-image'*) echo "${SAVED_WRITER:-}" ;;
  'container inspect'*'org.supabase-manager.ha-primary-image'*) echo "${SAVED_PRIMARY:-}" ;;
  'container inspect'*'org.supabase-manager.ha-seed-image'*) echo "${SAVED_SEED:-}" ;;
  'container inspect'*'org.supabase-manager.ha-etcd-image'*) echo "${SAVED_ETCD:-}" ;;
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
    if [[ "$*" == *NODE_HA_CONFIRM_WRITER=1* && "${OLD_IMAGE:-}" != yes ]]; then echo ha-confirm-writer-v1-ready; fi
    if [[ "$*" == *NODE_HA_TAKEOVER_DIR=* && "${OLD_IMAGE:-}" != yes ]]; then echo ha-takeover-v1-ready; fi
    if [[ "$*" == *NODE_HA_WRITER_GATES=* && "${OLD_IMAGE:-}" != yes ]]; then echo ha-writer-gates-v1-ready; fi
    if [[ "$*" == *NODE_HA_SINGLETON_GATES=* && "${OLD_TASK_IMAGE:-}" != yes ]]; then echo ha-singleton-gates-v1-ready; fi
    if [[ "$*" == *NODE_HA_S3_GATE=* && "${OLD_S3_IMAGE:-}" != yes ]]; then echo ha-s3-gate-v1-ready; fi
    if [[ "$*" == *DATABASE_BACKUP_ROOT=* && "${OLD_IMAGE:-}" != yes ]]; then echo node-backup-v1-ready; fi ;;
  'run -d '*) echo test-id ;;
  'exec -i -e NODE_ACTION=verify-next-term old /usr/local/bin/provisioner verify-next-term')
    python3 -I -c 'import json,sys; p=json.load(sys.stdin); assert p["handoff"]["Signature"]=="test-only-signed-grant" and (p["takeover"]["role"]=="replica")==("writer" in p)'
    [[ "${FAIL_VERIFY:-}" != yes ]] || exit 1
    echo ha-next-term-v1-ready ;;
  'exec -i -e NODE_ACTION=prepare-next-controller old /usr/local/bin/provisioner prepare-next-controller')
    python3 -I -c 'import json,sys; d=json.load(sys.stdin); assert d["handoff"]["Signature"]=="test-only-signed-grant" and d["standbys"]==[{"epoch":9007199254740993},{}]'
    printf '%s' "${PROPOSAL:-invalid}" ;;
  'exec -i -e NODE_ACTION=prepare-next-term old /usr/local/bin/provisioner prepare-next-term')
    [[ $(cat) == '{"Proof":{},"Signature":"test-only-signed-grant"}' ]] || exit 1
    printf '%s' "${PROPOSAL:-invalid}"
    [[ "${FAIL_PROPOSAL:-}" != yes ]] || exit 1 ;;
  'exec -e NODE_ACTION=prepare-confirmation '*)
    [[ "${FAIL_RECOVER:-}" != yes ]] || exit 1
    printf '{"handoff":{"Current":{"Seat":"B"}}}' ;;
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

# A proposal must never stop the running Agent or alter active directories.
: >"$TRACE"
(
  export EXISTING=old SAVED_MODE=runtime
  export PROPOSAL='{"writer":{"switch":{"epoch":9007199254740993}},"takeover":{"previous":{"Lease":9223372036854775806}}}'
  handoff="$tmp/handoff.json"
  printf '%s' '{"Proof":{},"Signature":"test-only-signed-grant"}' >"$handoff"
  chmod 0600 "$handoff"
  next=("$installer" prepare-next-term --state-dir "$STATE")
  deny "${next[@]}"
  deny "${next[@]}" --ha-handoff "$handoff" --runtime
  deny "$installer" start --state-dir "$STATE" --ha-handoff "$handoff"
  ln -s "$handoff" "$tmp/linked-grant"
  deny "${next[@]}" --ha-handoff "$tmp/linked-grant"
  for bad in missing empty public oversized malformed; do
    case "$bad" in
      missing) ;;
      empty) : >"$tmp/$bad"; chmod 0600 "$tmp/$bad" ;;
      public) cp "$handoff" "$tmp/$bad"; chmod 0644 "$tmp/$bad" ;;
      oversized) head -c 16385 /dev/zero >"$tmp/$bad"; chmod 0600 "$tmp/$bad" ;;
      malformed) printf 'not JSON' >"$tmp/$bad"; chmod 0600 "$tmp/$bad" ;;
    esac
    deny "${next[@]}" --ha-handoff "$tmp/$bad"
  done
  next+=(--ha-handoff "$handoff")
  deny "${next[@]}" --ha-handoff "$handoff"
  EXISTING='' deny "${next[@]}"
  OWNER=other deny "${next[@]}"
  SAVED_MODE=read-only deny "${next[@]}"
  STATUS=exited:0 deny "${next[@]}"
  deny "${next[@]}" --ha-output-dir "$STATE/next"
  if grep -q '^exec ' "$TRACE"; then exit 1; fi
  proposal="$tmp/proposal"
  FAIL_PROPOSAL=yes deny "${next[@]}" --ha-output-dir "$proposal"
  PROPOSAL='{"writer":{}}' deny "${next[@]}" --ha-output-dir "$proposal"
  PROPOSAL='{"writer":{"grantPort":0},"takeover":{"role":"replica"}}' deny "${next[@]}" --ha-output-dir "$proposal"
  [[ ! -e "$proposal" ]]
  [[ $("${next[@]}") == "$PROPOSAL" ]]
  "${next[@]}" --ha-output-dir "$proposal" >"$tmp/out"
  [[ ! -s "$tmp/out" ]]
  deny "${next[@]}" --ha-output-dir "$proposal"
  python3 -I - "$proposal" <<'PY'
import json, os, stat, sys
from pathlib import Path
directory = Path(sys.argv[1])
assert directory.stat().st_mode == stat.S_IFDIR | 0o700
for key, file in (("writer", "writer-ingress.json"), ("takeover", "takeover.json")):
    path = directory / file
    assert path.stat().st_mode == stat.S_IFREG | 0o600
    assert json.loads(path.read_bytes()) == json.loads(os.environ["PROPOSAL"])[key]
PY
  standbys="$tmp/standbys.json"
  control=("${next[@]}" --ha-standbys "$standbys" --ha-output-dir "$tmp/controller")
  deny "${control[@]}"
  printf '%s' '[{}]' >"$standbys"
  chmod 0600 "$standbys"
  deny "${control[@]}"
  printf '%s' '[{"epoch":9007199254740993},{}]' >"$standbys"
  deny "${control[@]}"
  chmod 0644 "$standbys"
  export PROPOSAL='{"takeover":{"role":"controller","previous":{"Lease":9223372036854775806}}}'
  deny "${control[@]}"
  chmod 0600 "$standbys"
  "${control[@]}"
  [[ ! -e "$tmp/controller/writer-ingress.json" ]]
  grep -q 9223372036854775806 "$tmp/controller/takeover.json"
  deny "${control[@]}"
  if grep -Eq 'container (stop|rm)|^run |signed-grant|handoff.json' "$TRACE"; then exit 1; fi
)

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

# Only runtime Agents may use an operator-supplied local immutable image.
etcd_id=sha256:$(printf '%064d' 7)
deny "${start[@]}" --read-only --ha-etcd-image "$etcd_id"
deny "${start[@]}" --runtime --ha-etcd-image etcd:latest
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" "${start[@]}"
[[ $(grep -c "NODE_HA_ETCD_IMAGE=$etcd_id" "$TRACE") == 2 ]]
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" "${start[@]}" --ha-etcd-image off
if grep -q NODE_HA_ETCD_IMAGE "$TRACE"; then exit 1; fi
seed_id=sha256:$(printf '%064d' 8)
deny "${start[@]}" --read-only --ha-seed-image "$seed_id"
deny "${start[@]}" --runtime --ha-seed-image "$seed_id"
deny "${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-seed-image latest
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-seed-image "$seed_id"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_SEED="$seed_id" "${start[@]}"
[[ $(grep -c "NODE_HA_SEED_IMAGE=$seed_id" "$TRACE") == 2 ]]
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_SEED="$seed_id" "${start[@]}" --ha-seed-image off
if grep -q NODE_HA_SEED_IMAGE "$TRACE"; then exit 1; fi
primary_id=sha256:$(printf '%064d' 9)
deny "${start[@]}" --read-only --ha-primary-image "$primary_id"
deny "${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-primary-image "$primary_id"
deny "${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-seed-image "$seed_id" --ha-primary-image latest
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-seed-image "$seed_id" --ha-primary-image "$primary_id"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_SEED="$seed_id" SAVED_PRIMARY="$primary_id" "${start[@]}"
[[ $(grep -c "NODE_HA_PRIMARY_IMAGE=$primary_id" "$TRACE") == 2 ]]
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_SEED="$seed_id" SAVED_PRIMARY="$primary_id" "${start[@]}" --ha-primary-image off
if grep -q NODE_HA_PRIMARY_IMAGE "$TRACE"; then exit 1; fi
deny "${start[@]}" --read-only --ha-standby-image "$primary_id"
deny "${start[@]}" --runtime --ha-standby-image "$primary_id"
deny "${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-standby-image latest
deny "${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-seed-image "$seed_id" --ha-primary-image "$primary_id" --ha-standby-image "$seed_id"
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" "${start[@]}"
[[ $(grep -c "NODE_HA_STANDBY_IMAGE=$primary_id" "$TRACE") == 2 ]]
if grep -q NODE_HA_PRIMARY_IMAGE "$TRACE"; then exit 1; fi
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" "${start[@]}" --ha-standby-image off
if grep -q NODE_HA_STANDBY_IMAGE "$TRACE"; then exit 1; fi


writer_id=sha256:$(printf '%064d' 10)
deny "${start[@]}" --read-only --ha-writer-image "$writer_id"
deny "${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-writer-image "$writer_id"
deny "${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id" --ha-writer-image latest
deny "${start[@]}" --runtime --ha-writer-image off --ha-writer-image off
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id" --ha-writer-image "$writer_id"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" "${start[@]}"
[[ $(grep -c "NODE_HA_WRITER_IMAGE=$writer_id" "$TRACE") == 2 ]]
[[ $(grep -c "org.supabase-manager.ha-writer-image=$writer_id" "$TRACE") == 2 ]]
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" "${start[@]}" --ha-writer-image off
if grep -q NODE_HA_WRITER_IMAGE "$TRACE"; then exit 1; fi
grep -q "NODE_HA_STANDBY_IMAGE=$primary_id" "$TRACE"

deny "${start[@]}" --read-only --ha-apps on
deny "${start[@]}" --runtime --ha-apps on
deny "${start[@]}" --runtime --ha-apps yes
deny "${start[@]}" --runtime --ha-apps off --ha-apps on
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id" --ha-writer-image "$writer_id" --ha-apps on
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" SAVED_APPS=on "${start[@]}"
[[ $(grep -c "NODE_HA_APPS=1" "$TRACE") == 2 ]]
[[ $(grep -c "org.supabase-manager.ha-apps=on" "$TRACE") == 2 ]]
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" SAVED_APPS=on "${start[@]}" --ha-apps off
if grep -q NODE_HA_APPS "$TRACE"; then exit 1; fi
grep -q "org.supabase-manager.ha-apps=off" "$TRACE"

if grep -q NODE_HA_APP_LOGS "$TRACE"; then exit 1; fi
deny "${start[@]}" --runtime --ha-app-logs on
deny "${start[@]}" --read-only --ha-app-logs on
deny "${start[@]}" --runtime --ha-app-logs invalid
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id" --ha-writer-image "$writer_id" --ha-apps on --ha-app-logs on
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" SAVED_APPS=on SAVED_APP_LOGS=on "${start[@]}"
[[ $(grep -c "NODE_HA_APP_LOGS=1" "$TRACE") == 2 ]]
[[ $(grep -c "org.supabase-manager.ha-app-logs=on" "$TRACE") == 2 ]]

! grep -q NODE_HA_READ_REPLICAS "$TRACE" || exit 1
deny "${start[@]}" --runtime --ha-read-replicas on
deny "${start[@]}" --read-only --ha-read-replicas on
deny "${start[@]}" --runtime --ha-read-replicas invalid
deny "${start[@]}" --runtime --ha-read-replicas off --ha-read-replicas on
: >"$TRACE"
"${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id" --ha-writer-image "$writer_id" --ha-apps on --ha-read-replicas on
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" SAVED_APPS=on SAVED_READ_REPLICAS=on "${start[@]}"
[[ $(grep -c "NODE_HA_READ_REPLICAS=1" "$TRACE") == 2 ]]
[[ $(grep -c "org.supabase-manager.ha-read-replicas=on" "$TRACE") == 2 ]]
: >"$TRACE"
EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" SAVED_APPS=on SAVED_READ_REPLICAS=on "${start[@]}" --ha-apps off
! grep -q NODE_HA_READ_REPLICAS "$TRACE" || exit 1
grep -q 'org.supabase-manager.ha-read-replicas=off' "$TRACE"

# The five S3 settings are only delivered to serve through a private env file.
storage_file="$tmp/ha-storage.env"
storage_ca="$tmp/storage-ca.pem"
storage_start=("${start[@]}" --runtime --project-root "$ROOT" --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id" --ha-writer-image "$writer_id" --ha-apps on)
cat >"$storage_file" <<'S3'
HA_STORAGE_S3_ENDPOINT=https://objects.example:9000
HA_STORAGE_S3_BUCKET=shared-objects
HA_STORAGE_S3_REGION=us-east-1
HA_STORAGE_S3_ACCESS_KEY_ID=test-access-storage
HA_STORAGE_S3_SECRET_ACCESS_KEY=test-secret-storage==
S3
chmod 600 "$storage_file"
: >"$TRACE"
deny "${start[@]}" --read-only --ha-storage-env-file "$storage_file"
deny "${start[@]}" --runtime --ha-storage-env-file "$storage_file"
deny "${storage_start[@]}" --ha-storage-env-file "$storage_file" --ha-storage-env-file off
deny "${storage_start[@]}" --ha-storage-env-file "$tmp/manager.env"
chmod 644 "$storage_file"
deny "${storage_start[@]}" --ha-storage-env-file "$storage_file"
chmod 600 "$storage_file"
for line in 'NODE_ACTION=join' 'HA_STORAGE_S3_BUCKET=wrong' 'HA_STORAGE_S3_CA_FILE=/missing.pem'; do
  cp "$storage_file" "$tmp/bad-storage"
  printf '%s\n' "$line" >>"$tmp/bad-storage"
  deny "${storage_start[@]}" --ha-storage-env-file "$tmp/bad-storage"
done
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
"${storage_start[@]}" --ha-storage-env-file "$storage_file"
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$tmp/test-key" -out "$storage_ca" -subj /CN=storage-test -days 1 >/dev/null 2>&1
printf 'HA_STORAGE_S3_CA_FILE=%s\n' "$storage_ca" >>"$storage_file"
saved_storage=(env EXISTING=old SAVED_MODE=runtime SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" SAVED_WRITER="$writer_id" SAVED_APPS=on SAVED_STORAGE_FILE="$storage_file")
"${saved_storage[@]}" "${start[@]}"
[[ $(grep -c -- "--env-file $storage_file" "$TRACE") == 2 ]]
grep -q "type=bind,source=$storage_ca,target=$storage_ca,readonly" "$TRACE"
if grep -Eq 'test-(access|secret)-storage|NODE_ACTION=check.*--env-file|--env-file.*NODE_ACTION=check' "$TRACE"; then exit 1; fi
: >"$TRACE"
"${saved_storage[@]}" "${start[@]}" --ha-storage-env-file off
"${saved_storage[@]}" "${start[@]}" --ha-apps off
if grep -q -- '--env-file' "$TRACE"; then exit 1; fi

# The writer journal is never stored under the read-only enrolled identity.
if grep -Eq 'NODE_HA_WRITER_INGRESS|NODE_HA_WRITER_DIR|/node-writer' "$TRACE"; then exit 1; fi
: >"$TRACE"
ingress=("${start[@]}" --runtime --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id" --ha-writer-ingress on)
deny "${start[@]}" --read-only --ha-writer-ingress on
deny "${start[@]}" --runtime --ha-writer-ingress yes
deny "${start[@]}" --runtime --ha-writer-ingress on
deny "${ingress[@]}" --ha-writer-ingress off
deny "${ingress[@]}"
journal="$STATE-writer"
mkdir -m 0700 "$journal"
ln -s "$secret_file" "$journal/writer-ingress.json"
deny "${ingress[@]}"
unlink "$journal/writer-ingress.json"
printf 'private-writer-placeholder' >"$journal/writer-ingress.json"
chmod 0600 "$journal/writer-ingress.json"
EXISTING='' deny "${ingress[@]}" --project-root "$journal/projects"
EXISTING='' deny "${ingress[@]}" --project-root /node-writer
FAIL_CHECK=yes deny "${ingress[@]}"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
: >"$TRACE"
"${ingress[@]}"
SAVED_INGRESS=on SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" "${start[@]}"
[[ $(grep -c "NODE_HA_WRITER_INGRESS=1" "$TRACE") == 4 ]]
[[ $(grep -c "NODE_HA_WRITER_DIR=/node-writer" "$TRACE") == 4 ]]
[[ $(grep -c "org.supabase-manager.ha-writer-ingress=on" "$TRACE") == 2 ]]
[[ $(grep -c "$STATE:/node:ro" "$TRACE") == 4 ]]
[[ $(grep -c "source=$journal,target=/node-writer,readonly .*NODE_ACTION=check" "$TRACE") == 2 ]]
[[ $(grep -c "source=$journal,target=/node-writer .*NODE_ACTION=serve" "$TRACE") == 2 ]]
gates=10.0.0.1:6101,10.0.0.2:6102,10.0.0.3:6103
gated=("${ingress[@]}" --ha-writer-image "$writer_id" --ha-writer-gates "$gates")
: >"$TRACE"
deny "${ingress[@]}" --ha-writer-gates "$gates"
deny "${gated[@]}" --ha-writer-gates off
OLD_IMAGE=yes deny "${gated[@]}"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
: >"$TRACE"
"${gated[@]}"
SAVED_GATES="$gates" "${ingress[@]}" --ha-writer-image "$writer_id"
[[ $(grep -Fc "NODE_HA_WRITER_GATES=$gates" "$TRACE") == 4 ]]
SAVED_GATES="$gates" "${ingress[@]}" --ha-writer-gates off
[[ $(grep -Fc "NODE_HA_WRITER_GATES=$gates" "$TRACE") == 4 ]]
s3_gate=9444,10.2.0.11:443,10.2.0.12,50
: >"$TRACE"
deny "${ingress[@]}" --ha-s3-gate "$s3_gate"
OLD_S3_IMAGE=yes deny "${gated[@]}" --ha-s3-gate "$s3_gate"
deny "${gated[@]}" --ha-s3-gate "$s3_gate" --ha-s3-gate off
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
: >"$TRACE"
"${gated[@]}" --ha-s3-gate "$s3_gate"
SAVED_S3_GATE="$s3_gate" "${gated[@]}"
SAVED_S3_GATE="$s3_gate" "${gated[@]}" --ha-s3-gate off
[[ $(grep -Fc "NODE_HA_S3_GATE=$s3_gate" "$TRACE") == 4 ]]
tasks=10.1.1.1,10.1.1.2,10.1.1.3,8444,8445,4
deny "${gated[@]}" --ha-singleton-gates "$tasks"
OLD_TASK_IMAGE=yes deny "${gated[@]}" --ha-s3-gate "$s3_gate" --ha-singleton-gates "$tasks"
: >"$TRACE"
"${gated[@]}" --ha-s3-gate "$s3_gate" --ha-singleton-gates "$tasks"
SAVED_S3_GATE="$s3_gate" SAVED_SINGLETON_GATES="$tasks" "${gated[@]}"
SAVED_S3_GATE="$s3_gate" SAVED_SINGLETON_GATES="$tasks" "${gated[@]}" --ha-singleton-gates off --ha-s3-gate off
[[ $(grep -Fc "NODE_HA_SINGLETON_GATES=$tasks" "$TRACE") == 4 ]]
if grep -q 'private-writer-placeholder'   "$TRACE"; then exit 1; fi
: >"$TRACE"
SAVED_INGRESS=on "${start[@]}" --ha-writer-ingress off
SAVED_INGRESS=on "${start[@]}" --read-only
if grep -Eq 'NODE_HA_WRITER_INGRESS|NODE_HA_WRITER_DIR|/node-writer' "$TRACE"; then exit 1; fi
[[ -s "$journal/writer-ingress.json" ]]

# Grant receiver setup derives only non-secret fields. No credentials are
# copied into the journal or into Docker CLI arguments.
: >"$TRACE"
grant="$tmp/standby-grant"
grant_state="$tmp/grant-state"
grant_journal="$grant_state-writer"
mkdir -m 0700 "$grant" "$grant_state"
printf '{"previous":{"Seat":"A"},"switch":{"leader":"B","epoch":1825689736123456789}}' >"$grant/writer-ingress.json"
printf '6421\n' >"$grant/grant-port"
openssl rand -base64 32 >"$grant/grant-key.pub"
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$grant/grant-server.key" -out "$grant/grant-server.crt" -subj /CN=grant-server -days 1 >/dev/null 2>&1
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$tmp/client-key" -out "$grant/grant-client.crt" -subj /CN=grant-client -days 1 >/dev/null 2>&1
cp "$grant/grant-client.crt" "$grant/grant-client-ca.crt"
chmod 0600 "$grant"/*
signed_start=("$installer" start --state-dir "$grant_state" --project-root "$ROOT" --runtime --ha-etcd-image "$etcd_id" --ha-standby-image "$primary_id")
signed=("${signed_start[@]}" --ha-writer-grant-dir "$grant")
export OWNER="$grant_state"
deny "${signed[@]}" --ha-writer-ingress off
deny "${signed[@]}" --ha-writer-grant-dir "$grant"
deny "${signed_start[@]}" --ha-writer-grant-dir "$ROOT"
deny "$installer" stop --state-dir "$grant_state" --ha-writer-grant-dir "$grant"
chmod 0644 "$grant/grant-server.key"
deny "${signed[@]}"
chmod 0600 "$grant/grant-server.key"
mv "$grant/grant-key.pub" "$tmp/key"
ln -s "$tmp/key" "$grant/grant-key.pub"
deny "${signed[@]}"
unlink "$grant/grant-key.pub"
printf 'not-base64' >"$grant/grant-key.pub"
chmod 0600 "$grant/grant-key.pub"
deny "${signed[@]}"
mv "$tmp/key" "$grant/grant-key.pub"
printf '5432' >"$grant/grant-port"
deny "${signed[@]}"
printf '6421' >"$grant/grant-port"
FAIL_CHECK=yes deny "${signed[@]}"
[[ ! -e "$grant_journal" ]]
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
: >"$TRACE"
"${signed[@]}"
SAVED_GRANT_DIR="$grant" SAVED_INGRESS=on "${signed_start[@]}"
python3 -I - "$grant" "$grant_journal" <<'PY'
import hashlib, json, ssl, sys
from pathlib import Path
src, dst = map(Path, sys.argv[1:])
expected = json.loads((src / "writer-ingress.json").read_bytes())
expected.update(grantKey=(src / "grant-key.pub").read_text().strip(), grantPort=6421,
                grantClientSHA256=hashlib.sha256(ssl.PEM_cert_to_DER_cert((src / "grant-client.crt").read_text())).hexdigest())
assert json.loads((dst / "writer-ingress.json").read_bytes()) == expected
PY
for file in grant-server.key grant-server.crt grant-client-ca.crt; do
  [[ ! -s "$grant_journal/$file" ]]
  [[ $(grep -Fc "source=$grant/$file,target=/node-writer/$file,readonly" "$TRACE") == 4 ]]
done
if grep -Eq 'PRIVATE KEY|BEGIN CERTIFICATE|grantKey|1825689736123456789' "$TRACE"; then exit 1; fi
: >"$TRACE"
printf '6422' >"$grant/grant-port"
deny "${signed[@]}"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
SAVED_GRANT_DIR="$grant" SAVED_INGRESS=on "${signed_start[@]}" --ha-writer-ingress off
if grep -Eq 'NODE_HA_WRITER_INGRESS|/node-writer|grant-server.key' "$TRACE"; then exit 1; fi

# The controller needs no local PostgreSQL image. The sampler also requires
# the runtime Agent to have standby and etcd support. Only serve sees DNS
# overrides and neither invocation receives key material in arguments.
unset OWNER
takeover="$tmp/takeover"
mkdir -m 0700 "$takeover"
printf 'private-controller-key-do-not-print' >"$takeover/issuer.key"
chmod 0600 "$takeover/issuer.key"
hosts='"dcsHosts":{"dcs-a":"10.2.0.1","dcs-b":"172.18.0.2","dcs-c":"192.168.2.3"}'
configuration() {
  printf '{%s,%s}\n' "$1" "${2:-$hosts}" >"$takeover/takeover.json"
  chmod 0600 "$takeover/takeover.json"
}
configuration '"role":"controller"'
controller=("${start[@]}" --runtime --ha-takeover-dir "$takeover")
: >"$TRACE"
deny "${start[@]}" --read-only --ha-takeover-dir "$takeover"
deny "$installer" stop --state-dir "$STATE" --ha-takeover-dir "$takeover"
deny "$installer" prepare --state-dir "$STATE" --id node-a --address 10.0.0.1:9443 --ha-takeover-dir "$takeover"
deny "${controller[@]}" --ha-takeover-dir off
deny "${start[@]}" --runtime --ha-takeover-dir "$tmp/alias/takeover"
deny "${start[@]}" --runtime --ha-takeover-dir "$ROOT"
deny "${start[@]}" --runtime --ha-takeover-dir "$journal"
chmod 0755 "$takeover"
deny "${controller[@]}"
chmod 0700 "$takeover"
chmod 0644 "$takeover/issuer.key"
deny "${controller[@]}"
chmod 0600 "$takeover/issuer.key"
ln -s "$secret_file" "$takeover/foreign.key"
deny "${controller[@]}"
unlink "$takeover/foreign.key"
for ip in '127.0.0.1' '1.1.1.1' '172.18.0.2' '10.0.0.1 --privileged' '::1'; do
  configuration '"role":"controller"' "${hosts/10.2.0.1/$ip}"
  deny "${controller[@]}"
done
configuration '"role":"controller","role":"controller"'
deny "${controller[@]}"
configuration '"role":"unknown"'
deny "${controller[@]}"
configuration '"role":"controller"'
FAIL_CHECK=yes deny "${controller[@]}"
OLD_IMAGE=yes deny "${controller[@]}"
if grep -Eq 'container (stop|rm)|run -d |private-controller-key-do-not-print' "$TRACE"; then exit 1; fi
: >"$TRACE"
"${controller[@]}"
SAVED_TAKEOVER_DIR="$takeover" "${start[@]}"
[[ $(grep -Fc "source=$takeover,target=/node-takeover,readonly" "$TRACE") == 4 ]]
[[ $(grep -Fc "NODE_HA_TAKEOVER_DIR=/node-takeover" "$TRACE") == 4 ]]
[[ $(grep -Fc "org.supabase-manager.ha-takeover-dir=$takeover" "$TRACE") == 2 ]]
[[ $(grep -Fc -- '--add-host dcs-a:10.2.0.1 --add-host dcs-b:172.18.0.2 --add-host dcs-c:192.168.2.3' "$TRACE") == 2 ]]
if grep 'NODE_ACTION=check' "$TRACE" | grep -Eq 'docker.sock|--add-host'; then exit 1; fi
if grep -Eq 'private-controller-key-do-not-print|issuer.key' "$TRACE"; then exit 1; fi
: >"$TRACE"
SAVED_TAKEOVER_DIR="$takeover" "${start[@]}" --ha-takeover-dir off
SAVED_TAKEOVER_DIR="$takeover" "${start[@]}" --read-only
if grep -Eq 'NODE_HA_TAKEOVER_DIR|/node-takeover|--add-host' "$TRACE"; then exit 1; fi
[[ -s "$takeover/issuer.key" ]]
for role in replacement replica controller; do
  section=replica
  if [[ "$role" == replacement ]]; then section=replacement; fi
  configuration "\"role\":\"$role\",\"$section\":{}"
  : >"$TRACE"
  deny "${controller[@]}"
  deny "${controller[@]}" --ha-etcd-image "$etcd_id"
  if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
  SAVED_TAKEOVER_DIR="$takeover" SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id" "${join[@]}" <<<test-invitation
  if grep 'NODE_ACTION=join' "$TRACE" | grep -Eq 'TAKEOVER|node-takeover|--add-host'; then exit 1; fi
  [[ $(grep -Fc "NODE_HA_STANDBY_IMAGE=$primary_id" "$TRACE") == 2 ]]
  [[ $(grep -Fc "NODE_HA_ETCD_IMAGE=$etcd_id" "$TRACE") == 2 ]]
  [[ $(grep -Fc "NODE_HA_TAKEOVER_DIR=/node-takeover" "$TRACE") == 2 ]]
done

# Mock only the Agent check. Exercise staging, rejection and publication.
export OWNER="$grant_state"
printf '6421' >"$grant/grant-port"
printf '{"grantHistory":[{}],"previous":{"Seat":"C"}}' >"$grant/writer-ingress.json"
rotate=("${signed[@]}" --ha-takeover-dir "$takeover")
cp "$grant_journal/writer-ingress.json" "$tmp/before"
: >"$TRACE"
FAIL_CHECK=yes deny "${rotate[@]}"
cmp "$tmp/before" "$grant_journal/writer-ingress.json"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
"${rotate[@]}"
grep -q grantHistory "$grant_journal/writer-ingress.json"
grep -q 'target=/node-writer/writer-ingress.json,readonly' "$TRACE"
printf '{"handoff":{}}' >"$tmp/confirmed"
chmod 0600 "$tmp/confirmed"
confirm=("${signed_start[@]}" --ha-confirm-writer "$tmp/confirmed")
: >"$TRACE"
OLD_IMAGE=yes deny "${confirm[@]}"
FAIL_CHECK=yes deny "${confirm[@]}"
deny "${confirm[@]}" --ha-writer-grant-dir "$grant"
grep -q grantHistory "$grant_journal/writer-ingress.json"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
SAVED_GRANT_DIR="$grant" SAVED_TAKEOVER_DIR="$takeover" "${confirm[@]}"
cmp "$tmp/confirmed" "$grant_journal/writer-ingress.json"
if grep -Eq 'NODE_HA_TAKEOVER_DIR|grant-server.key' "$TRACE"; then exit 1; fi

auto=("${signed_start[@]}" --ha-confirm-writer recovered)
: >"$TRACE"
EXISTING='' deny "${auto[@]}"
EXISTING=old FAIL_RECOVER=yes deny "${auto[@]}"
EXISTING=old FAIL_CHECK=yes deny "${auto[@]}"
cmp "$tmp/confirmed" "$grant_journal/writer-ingress.json"
if grep -Eq 'container (stop|rm)|run -d ' "$TRACE"; then exit 1; fi
EXISTING=old "${auto[@]}"
grep -q '"Seat":"B"' "$grant_journal/writer-ingress.json"
if grep -q '"Seat"' "$TRACE"; then exit 1; fi
(
  export EXISTING=old SAVED_MODE=runtime SAVED_TAKEOVER_DIR="$takeover"
  unset OWNER
  proposed="$tmp/term-input"
  mkdir -m 0700 "$proposed"
  configuration '"role":"controller"'
  cp "$takeover/takeover.json" "$proposed/"
  activate=("$installer" activate-next-term --ha-handoff "$tmp/handoff.json" --ha-proposal-dir "$proposed")
  : >"$TRACE"
  deny "${activate[@]}" --state-dir "$STATE"
  activate+=(--confirm-writer-recovered)
  FAIL_VERIFY=yes deny "${activate[@]}" --state-dir "$STATE"
  FAIL_CHECK=yes deny "${activate[@]}" --state-dir "$STATE"
  if grep -Eq 'container (stop|rm)|run -d ' "$TRACE" || compgen -G "$STATE.term.*"; then exit 1; fi
  "${activate[@]}" --state-dir "$STATE"
  cmp "$STATE".term.*/takeover/issuer.key "$takeover/issuer.key"
  export OWNER="$grant_state" SAVED_GRANT_DIR="$grant" SAVED_INGRESS=on SAVED_ETCD="$etcd_id" SAVED_STANDBY="$primary_id"
  configuration '"role":"replica","replica":{}'
  cp "$takeover/takeover.json" "$proposed/"
  : >"$TRACE"
  deny "${activate[@]}" --state-dir "$grant_state"
  cp "$grant/writer-ingress.json" "$proposed/"
  FAIL_CHECK=yes deny "${activate[@]}" --state-dir "$grant_state"
  if grep -Eq 'container (stop|rm)|run -d ' "$TRACE" || compgen -G "$grant_state.term.*"; then exit 1; fi
  "${activate[@]}" --state-dir "$grant_state"
  cmp "$grant_state".term.*/grant/grant-server.key "$grant/grant-server.key"
  grep -q grantHistory "$grant_journal/writer-ingress.json"
  if grep -Eq 'signed-grant|private-controller-key-do-not-print' "$TRACE"; then exit 1; fi
)
printf 'node installer smoke test passed\n'

#!/usr/bin/env bash
# Exercise the CLI with a recording Docker stub. No daemon or external service.
set -euo pipefail
umask 077
installer=$(cd "$(dirname "$0")" && pwd)/install-ha-read-cache.sh
tmp=$(mktemp -d)
tmp=$(cd "$tmp" && pwd -P)
trap 'rm -rf "$tmp"' EXIT
export HA_TEST_TRACE="$tmp/trace" PATH="$tmp:$PATH"
export HA_TEST_SERVER=0123456789abcdef0123456789abcdef
export HA_TEST_ID=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
cat >"$tmp/docker" <<'STUB'
#!/usr/bin/env bash
set -eu
printf '%s\n' "$@" >>"$HA_TEST_TRACE"
case "$1:$2" in
  network:inspect) echo "sbi-ha-$HA_TEST_SERVER $HA_TEST_ID ${NET_FACTS:-true bridge false}" ;;
  run:--detach) echo "$HA_TEST_ID" ;;
  container:inspect) echo "${HEALTH:-healthy}" ;;
  container:exec) echo '{"ready":true}' ;;
  container:ls) echo "${OWNER_ID-$HA_TEST_ID}" ;;
  container:stop|container:rm) [[ ${!#} == "$HA_TEST_ID" ]] ;;
  *) exit 93 ;;
esac
STUB
chmod +x "$tmp/docker"
dir="$tmp/cache credentials"
mkdir "$dir"
for f in redis-url database-url jwt-secret; do printf 'sensitive-test-data' >"$dir/$f"; done
base=(--server-id "$HA_TEST_SERVER" --seat b)
start=(start "${base[@]}" --relation sbi_products --secrets-dir "$dir")
reject() {
  : >"$HA_TEST_TRACE"
  if "$installer" "$@" >/dev/null 2>&1; then echo "unexpected acceptance" >&2; exit 1; fi
  if grep -Eq '^(run|stop|rm)$' "$HA_TEST_TRACE"; then echo 'unsafe mutation' >&2; exit 1; fi
}
"$installer" "${start[@]}" --ttl 2s --issuer test --audience authenticated | grep -Fq 'http://read-cache-b:8081'
for item in "--pull=never" "--read-only" "--cap-drop=ALL" "--security-opt=no-new-privileges" \
            "CACHE_NAMESPACE=$HA_TEST_SERVER" "CACHE_RELATION=sbi_products" \
            "CACHE_ORIGIN=http://managed-gateway-b:8080" "CACHE_TTL=2s" \
            "CACHE_ISSUER=test" "CACHE_AUDIENCE=authenticated" "read-cache-b" \
            "CACHE_JWT_FILE=/run/cache/jwt-secret" "CACHE_REDIS_FILE=/run/cache/redis-url" \
            "CACHE_DATABASE_FILE=/run/cache/database-url"; do
  grep -Fxq -- "$item" "$HA_TEST_TRACE"
done
[[ $(grep -c ',readonly$' "$HA_TEST_TRACE") == 3 ]]
if grep -Eq 'sensitive-test-data|pg-ca.crt|^(-p|-P|--publish|--privileged|--network=host)' "$HA_TEST_TRACE"; then exit 1; fi
grep -Fxq 'CACHE_COMMERCE=off' "$HA_TEST_TRACE"
"$installer" "${start[@]}" --commerce on >/dev/null
grep -Fxq 'CACHE_COMMERCE=on' "$HA_TEST_TRACE"
grep -Fxq 'CACHE_P6=off' "$HA_TEST_TRACE"
reject "${start[@]}" --p6 on
reject "${start[@]}" --commerce on --p6 invalid
"$installer" "${start[@]}" --commerce on --p6 on >/dev/null
grep -Fxq 'CACHE_P6=on' "$HA_TEST_TRACE"
reject "${start[@]}" --batch on
reject "${start[@]}" --commerce on --batch on
printf 'sensitive-test-data' >"$dir/batch-url"
"$installer" "${start[@]}" --commerce on --batch on >/dev/null
grep -Fxq 'CACHE_BATCH_FILE=/run/cache/batch-url' "$HA_TEST_TRACE"
grep -Fq 'target=/run/cache/batch-url,readonly' "$HA_TEST_TRACE"
reject "${start[@]}" --read-pool on
reject "${start[@]}" --commerce on --read-pool on
printf 'sensitive-test-data' >"$dir/order-urls"
"$installer" "${start[@]}" --commerce on --read-pool on >/dev/null
grep -Fxq 'CACHE_ORDER_REPLICAS_FILE=/run/cache/order-urls' "$HA_TEST_TRACE"
grep -Fxq 'CACHE_READ_POOL=http://managed-gateway-b:8080' "$HA_TEST_TRACE"
grep -Fq 'target=/run/cache/order-urls,readonly' "$HA_TEST_TRACE"
reject "${start[@]}" --commerce invalid
reject start "${base[@]}" --relation other --secrets-dir "$dir" --commerce on
printf 'test-only CA' >"$dir/pg-ca.crt"
NET_FACTS='true overlay true' "$installer" "${start[@]}" >/dev/null
grep -Fq 'target=/run/cache/pg-ca.crt,readonly' "$HA_TEST_TRACE"
NET_FACTS='false bridge false' reject "${start[@]}"
NET_FACTS='true overlay false' reject "${start[@]}"
reject "${start[@]}" --seat a
reject "${start[@]}" --origin ha-edge
for invalid in 0s 31s 3600s garbage; do reject "${start[@]}" --ttl "$invalid"; done
reject start "${base[@]}" --relation public.sbi_products --secrets-dir "$dir"
reject start "${base[@]}" --relation sbi_products --secrets-dir "$dir/.."
reject stop --server-id bad --seat a
chmod 0644 "$dir/redis-url"
reject "${start[@]}"
chmod 0600 "$dir/redis-url"
mv "$dir/jwt-secret" "$dir/real"
ln -s real "$dir/jwt-secret"
reject "${start[@]}"
OWNER_ID='' reject stop "${base[@]}"
OWNER_ID=$'123\n456' reject stop "${base[@]}"
"$installer" stop "${base[@]}"
grep -Fxq "label=io.supabase-manager.ha.read-cache=sbi-ha-$HA_TEST_SERVER-read-cache-b" "$HA_TEST_TRACE"
grep -Fxq 'rm' "$HA_TEST_TRACE"
echo 'HA read cache installer checks passed'

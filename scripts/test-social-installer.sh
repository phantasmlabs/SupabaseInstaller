#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
mkdir -p "$root"/{scripts,deploy,bin}
cp scripts/{install-supabase-manager,social-gateway-install}.sh "$root/scripts/"
cp deploy/.env.example deploy/docker-compose{,.auth-admin,.social,.social-ha,.grant-quorum}.yml "$root/deploy/"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=login.example.test \
 -addext 'subjectAltName=DNS:login.example.test,DNS:other.example.test,DNS:manager.example.test' \
 -keyout "$root/key.pem" -out "$root/cert.pem" 2>/dev/null
printf '#!/bin/sh\nexit 0\n' > "$root/scripts/install-nginx-proxy-agent.sh"
printf '#!/bin/sh\nexit 0\n' > "$root/bin/systemctl"
printf '#!/bin/sh\necho "$@" >> "$LOG"\nexit "${FAIL_COMPOSE:-0}"\n' > "$root/bin/docker"
printf '#!/bin/sh\nexit "${FAIL_NGINX:-0}"\n' > "$root/bin/nginx"
chmod +x "$root"/bin/* "$root/scripts/install-nginx-proxy-agent.sh"
run() {
  SUPABASE_MANAGER_TEST_SKIP_HOST_CHECKS=1 LOG="$root/log" PATH="$root/bin:$PATH" \
    bash "$root/scripts/install-supabase-manager.sh" --non-interactive \
    --public-origin https://manager.example.test --certificate-file "$root/cert.pem" \
    --certificate-key-file "$root/key.pem" --project-root "$root/data" "$@"
}
for bad in http://login.example.test https://manager.example.test https://wrong.example.test https://login.example.test/path; do
  if run --social-origin "$bad"; then exit 1; fi
done
test ! -e "$root/log"
run --social-origin https://login.example.test
run
site="$root/deploy/test-sites/supabase-social-gateway.conf"
grep -q 'server_name login.example.test;' "$site"
grep -q '127.0.0.1:18081 max_fails' "$site"
test "$(grep -c 'docker-compose.social.yml .* up -d' "$root/log")" = 2
check_site() {
if [[ ${SOCIAL_TEST_NGINX:-0} == 1 ]]; then
  docker run --rm --network none --entrypoint nginx \
    -v "$site:/etc/nginx/conf.d/default.conf:ro" \
    -v "$root/cert.pem:$root/cert.pem:ro" -v "$root/key.pem:$root/key.pem:ro" nginx:alpine -t
fi
}
check_site
cp "$site" "$root/previous"
if FAIL_NGINX=1 run --force --social-origin https://other.example.test; then exit 1; fi
cmp "$site" "$root/previous"
grep -qx 'SOCIAL_GATEWAY_ORIGIN=https://login.example.test' "$root/deploy/.env"
if FAIL_COMPOSE=1 run --force --social-origin https://other.example.test; then exit 1; fi
cmp "$site" "$root/previous"
grep -qx 'SOCIAL_GATEWAY_ORIGIN=https://login.example.test' "$root/deploy/.env"
if run --force --mode cluster --social-origin https://login.example.test; then exit 1; fi
cat >>"$root/deploy/.env" <<'ENV'
HA_SOCIAL_SERVER_ID=0123456789abcdef0123456789abcdef
HA_SOCIAL_API_ORIGIN=https://api.example.test
HA_SOCIAL_ADMIN_ORIGIN=https://private.example.test
HA_SOCIAL_SITE_ORIGIN=https://app.example.test
ENV
export HA_APP_SERVICES=auth
run --force --mode cluster --social-origin https://login.example.test
grep -q '127.0.0.1:18082 max_fails' "$site"
grep -q 'docker-compose.social-ha.yml .* up -d' "$root/log"
check_site
echo 'MANAGER_FAILOVER=1' >>"$root/deploy/.env"
if run --mode cluster; then exit 1; fi
grep -v '^MANAGER_FAILOVER=' "$root/deploy/.env" >"$root/standalone.env"
cat "$root/standalone.env" >"$root/deploy/.env"
echo 'SOCIAL_GRANT_EPOCH=0123456789abcdef0123456789abcdef' >>"$root/deploy/.env"
if run --mode cluster; then exit 1; fi
mkdir -p "$root/grant"
cp "$root/cert.pem" "$root/grant/server-ca.crt"
cp "$root/cert.pem" "$root/grant/client.crt"
cp "$root/key.pem" "$root/grant/client.key"
echo "SOCIAL_ETCD_TLS_DIR=$root/grant" >>"$root/deploy/.env"
echo "SOCIAL_ETCD_ENDPOINTS=https://grant-a:2379,https://grant-b:2379,https://grant-c:2379" >>"$root/deploy/.env"
run --mode cluster
grep -q 'docker-compose.grant-quorum.yml .* up -d' "$root/log"
echo 'HA_SOCIAL_MANUAL_LINKING=true' >>"$root/deploy/.env"
run --mode cluster
echo 'HA_SOCIAL_MANUAL_LINKING=false' >>"$root/deploy/.env"
if run --mode cluster; then exit 1; fi
echo 'Social installer and Nginx rollback checks passed'

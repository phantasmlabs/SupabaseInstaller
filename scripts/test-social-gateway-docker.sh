#!/usr/bin/env bash
# Isolated smoke test. Does not need a real project, domain or Provisioner.
set -euo pipefail
cd "$(dirname "$0")/.."
name="sbi-social-$(openssl rand -hex 6)"
export MASTER_ENCRYPTION_KEY=$(openssl rand -base64 32)
export PROVISIONER_TOKEN=$(openssl rand -hex 32)
export SOCIAL_GATEWAY_ORIGIN=https://login.example.test
export PUBLIC_ORIGIN=https://manager.example.test
export MANAGER_MODE=standalone
export MANAGER_IMAGE_TAG=${SOCIAL_TEST_TAG:-social-standalone-check}
export HA_APP_SERVICES=""
files=(-f deploy/docker-compose.yml -f deploy/docker-compose.social.yml)
targets=(oauth-gateway)
if [[ ${SOCIAL_TEST_HA:-0} == 1 ]]; then
  export MANAGER_MODE=cluster HA_APP_SERVICES=auth
  export HA_SOCIAL_SERVER_ID=0123456789abcdef0123456789abcdef HA_SOCIAL_API_ORIGIN=https://api.example.test
  export HA_SOCIAL_SITE_ORIGIN=https://app.example.test HA_SOCIAL_ADMIN_ORIGIN=https://private.example.test
  files+=(-f deploy/docker-compose.social-ha.yml)
  targets+=(oauth-gateway-b)
fi
override=$(mktemp)
compose() {
  docker compose --env-file /dev/null -p "$name" "${files[@]}" -f "$override" "$@"
}
cleanup() {
  compose down --volumes --timeout 3 >/dev/null
  rm -f "$override"
}
trap cleanup EXIT
cat >"$override" <<'YAML'
services:
  manager:
    ports: !reset []
    depends_on: !reset {}
    healthcheck:
      test: [CMD, wget, -q, --spider, http://127.0.0.1:8080/health/live]
      interval: 1s
  oauth-gateway:
    ports: !reset []
    healthcheck:
      interval: 1s
YAML
if [[ $MANAGER_MODE == cluster ]]; then
  cat >>"$override" <<'YAML'
  oauth-gateway-b:
    ports: !reset []
    healthcheck:
      interval: 1s
YAML
fi
compose up -d --no-build --pull never --wait --wait-timeout 45 "${targets[@]}"
[[ "$(compose exec -T manager id -u)" == 10001 ]]
[[ "$(compose exec -T manager stat -c '%u:%a' /run/social/config.sock)" == 10001:600 ]]
for target in "${targets[@]}"; do
  id=$(compose ps -q "$target")
  settings=$(docker inspect --format '{{.Config.User}} {{.HostConfig.ReadonlyRootfs}} {{range .Mounts}}{{if eq .Destination "/run/social"}}{{.RW}}{{end}}{{end}} {{json .HostConfig.CapDrop}} {{json .HostConfig.SecurityOpt}}' "$id")
  [[ "$settings" == '10001:10001 true false ["ALL"] ["no-new-privileges:true"]' ]] || {
    echo "Unexpected gateway isolation settings for $target" >&2
    exit 1
  }
done
echo "Gateway isolation and Manager socket permissions verified"
compose exec -T oauth-gateway /gateway healthcheck
compose exec -T manager wget -q -O /dev/null http://oauth-gateway:8081/health/ready
if compose exec -T manager wget -q -O /dev/null http://oauth-gateway:8081/api/projects; then exit 1; fi
if [[ $MANAGER_MODE == cluster ]]; then
  compose stop oauth-gateway
  compose exec -T manager wget -q -O /dev/null http://oauth-gateway-b:8081/health/ready
  compose start oauth-gateway
  compose exec -T oauth-gateway /gateway healthcheck
fi
compose stop manager
for target in "${targets[@]}"; do
  if compose exec -T "$target" /gateway healthcheck; then exit 1; fi
done
compose start manager
for attempt in {1..20}; do
  if compose exec -T oauth-gateway /gateway healthcheck; then
    for target in "${targets[@]}"; do compose exec -T "$target" /gateway healthcheck; done
    echo "Gateway ready after Manager restart"
    exit 0
  fi
  sleep 1
done
exit 1

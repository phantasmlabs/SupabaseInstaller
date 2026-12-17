#!/usr/bin/env bash
# Render only. No pull, build, load or container startup.
set -euo pipefail
cd "$(dirname "$0")/.."
export MASTER_ENCRYPTION_KEY=fixture PROVISIONER_TOKEN=fixture MANAGER_IMAGE_TAG=existing
export MANAGER_MODE=cluster HA_APP_SERVICES=auth SOCIAL_OFFLINE_TAG=staged
export SOCIAL_GATEWAY_ORIGIN=https://login.example.test HA_SOCIAL_SERVER_ID=0123456789abcdef0123456789abcdef
export HA_SOCIAL_ADMIN_ORIGIN=https://admin.example.test HA_SOCIAL_API_ORIGIN=https://api.example.test
export HA_SOCIAL_SITE_ORIGIN=https://app.example.test HA_SOCIAL_TLS_DIR=/tmp/test-cert
export HA_SOCIAL_BIND_IP=10.10.1.4 HA_SOCIAL_MANAGER_IP=10.10.1.5 HA_SOCIAL_LOGIN_IP=192.0.2.10
export HA_SOCIAL_NETWORK=sbi-ha-$HA_SOCIAL_SERVER_ID
for mode in manager edge; do
  files=(-f deploy/docker-compose.social-edge.yml -f deploy/docker-compose.social-edge-offline.yml)
  if [[ $mode == manager ]]; then
    files=(-f deploy/docker-compose.yml -f deploy/docker-compose.social.yml -f deploy/docker-compose.social-ha.yml -f deploy/docker-compose.social-ha-offline.yml)
  fi
  docker compose --env-file /dev/null "${files[@]}" config --format json | python3 -I - "$mode" 3<&0 <<'PY'
import json,os,sys
services=json.load(os.fdopen(3))["services"]
if sys.argv[1]=="manager":
    assert services["manager"]["image"]=="supabase-manager:existing"
    targets=["oauth-gateway","oauth-gateway-b"]
else:
    targets=["social-edge"]
for target in targets:
    item=services[target]
    assert item["image"]=="supabase-"+targets[0]+":staged"
    assert "build" not in item and item["pull_policy"]=="never"
    assert item["read_only"] and "ALL" in item["cap_drop"]
print("Offline configuration verified:", *targets)
PY
done

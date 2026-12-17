#!/usr/bin/env bash
# Offline release checks. Never target an installed project or a real provider.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ $# -ne 2 || "$1" != /* || "$2" != /* || ! -d "$1" || ! -f "$2" ]]; then
  echo 'Usage: scripts/accept-social-login.sh ABSOLUTE_LAB_CACHE ABSOLUTE_SUPABASE_JS_UMD' >&2
  exit 2
fi
cache=$1
sdk=$2
command -v "${PLAYWRIGHT_CLI:-playwright-cli}" >/dev/null
export GOPROXY=off
step() {
  printf '\n== %s ==\n' "$1"
  shift
  "$@"
}
step 'Go services, migrations and agent protocol' go test -count=1 ./internal/{social,socialedge,contracts,haapps,hapgprimary,nodeapi} ./apps/manager/cmd/manager ./apps/manager/internal/{store,nodes,hapreflight,authadmin,httpapi,provisioner,socialstate} ./apps/provisioner/internal/{compose,runtime,server}
step 'SDK guardrails' node --test scripts/test-social-login.mjs
step 'Console' npm run test --workspace apps/web -- --run UsersPage SignInProvidersPage AuthenticationWorkspace WriterPanel DatabaseStartup
step 'Production web bundle' npm run build --workspace apps/web
step 'Installer and reverse proxy rollback' bash scripts/test-social-installer.sh
step 'Pinned Manager upgrade and rollback' python3 -I -B scripts/test-manager-upgrade.py
step 'HA read-only statistics' python3 -I -B scripts/test-social-ha-report.py "$cache"
if [[ -n ${SOCIAL_TEST_TAG:-} ]]; then
  step 'Candidate standalone gateway' env SOCIAL_TEST_HA=0 bash scripts/test-social-gateway-docker.sh
  step 'Candidate HA gateways' env SOCIAL_TEST_HA=1 bash scripts/test-social-gateway-docker.sh
else
  echo 'Candidate gateway images skipped. Set SOCIAL_TEST_TAG to check prebuilt images.'
fi
step 'Provider registration matrix' python3 -I -B scripts/check-social-login.py
for provider in wechat weibo alipay taobao douyin tiktok; do
  step "Standard SDK $provider" python3 -I -B scripts/ha-lab/social.py --standard --provider "$provider" --browser-sdk "$sdk" "$cache"
done
step 'Standard simultaneous identities' python3 -I -B scripts/ha-lab/social.py --standard --multi "$cache"
step 'HA simultaneous identities and browser' python3 -I -B scripts/ha-lab/social.py --multi --browser-sdk "$sdk" "$cache"
for provider in wechat weibo alipay taobao douyin tiktok; do
  step "HA election $provider" python3 -I -B scripts/ha-lab/social.py --provider "$provider" "$cache"
done
echo 'Social login offline release checks passed. Live provider approval is separate.'

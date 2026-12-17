#!/usr/bin/env bash
# Exercise cleanup without contacting Docker or running any integration test.
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/sbi-cleanup-test.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT
export TMPDIR="$work"
export PATH="$work:$PATH"
export SUPABASE_MANAGER_E2E_COMPOSE_PROJECT="sbi-cleanup-test"
export PROJECT_ROOT=/should-not-be-mounted NGINX_PROXY_MODE=required MANAGER_MODE=cluster
export MANAGER_BACKUP_SCHEDULE=untrusted DATABASE_BACKUP_ROOT=/should-not-be-mounted DATABASE_BACKUP_KEY_FILE=/should-not-be-mounted
cat > "$work/docker" <<'MOCK'
#!/usr/bin/env bash
set -eu
echo "$*" >> "$TRACE"
if [[ "$1" == compose ]]; then
	[[ -z "${PROJECT_ROOT:-}" && "$NGINX_PROXY_MODE" == disabled ]] || exit 82
	[[ "$MANAGER_MODE" == standalone ]] || exit 83
	[[ -z "${MANAGER_BACKUP_SCHEDULE:-}${DATABASE_BACKUP_ROOT:-}${DATABASE_BACKUP_KEY_FILE:-}" ]] || exit 85
	while [[ $# -gt 0 && "$1" != --env-file ]]; do shift; done
	[[ $# -ge 2 ]] && grep -qx 'MANAGER_MODE=standalone' "$2" || exit 84
	grep -Eq '^MANAGER_PORT=127\.0\.0\.1:[0-9]+$' "$2" || exit 86
elif [[ "$1" == ps && "$SCENARIO" == existing ]]; then
	echo pre-existing
fi
MOCK
cat > "$work/go" <<'MOCK'
#!/usr/bin/env bash
set -eu
case "$*" in
	*TestConfigurationReconcile*)
		echo supabase-manager-task10-111 > "$SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE" ;;
	*TestFunctionLogs*)
		echo supabase-manager-task10-222 > "$SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE"
		if [[ "$SCENARIO" == failed ]]; then exit 37; fi ;;
	*TestStandaloneCapacity*)
		if [[ "$SCENARIO" == invalid ]]; then
			echo unrelated-project > "$SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE"
		else
			echo supabase-manager-task10-333 > "$SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE"
		fi ;;
esac
MOCK
printf '#!/bin/sh\nexit 0\n' > "$work/make"
chmod +x "$work"/{docker,go,make}
run_case() {
	export SCENARIO="$1" TRACE="$work/$1.log"
	local expected="$2" status=0
	shift 2
	bash "$repo/scripts/run-acceptance.sh" "$@" >"$work/$SCENARIO.out" 2>&1 || status=$?
	if [[ "$status" != "$expected" ]]; then
		cat "$work/$SCENARIO.out" >&2
		echo "$SCENARIO status $status, expected $expected" >&2
		exit 1
	fi
	if [[ "$SCENARIO" == existing ]]; then
		if grep -q '^compose ' "$TRACE"; then exit 1; fi
		return
	fi
	grep -q ' down -v --remove-orphans' "$TRACE"
	if grep -q 'unrelated-project' "$TRACE"; then exit 1; fi
	if [[ "${1:-}" == --capacity ]]; then return; fi
	for id in 111 222; do
		grep -qF "volume ls -q --filter label=com.docker.compose.project=supabase-manager-task10-$id" "$TRACE"
	done
}
run_case success 0
run_case failed 37
run_case existing 1
run_case invalid 1 --capacity
run_case capacity 0 --capacity
grep -qF 'volume ls -q --filter label=com.docker.compose.project=supabase-manager-task10-333' "$TRACE"
if compgen -G "$work/supabase-manager-acceptance.*" >/dev/null; then exit 1; fi
echo "acceptance isolation and cleanup tests passed"

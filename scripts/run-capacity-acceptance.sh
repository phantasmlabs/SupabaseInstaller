#!/usr/bin/env bash
# Disposable P0 baseline only. Leave the report outside the project root.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
report="${1:-$PWD/standalone-capacity-$(date -u +%Y%m%dT%H%M%SZ).json}"
if [[ $# -gt 1 || -e "$report" || -L "$report" || ! -d "$(dirname "$report")" ]]; then
	echo "usage: $0 [new-report.json] (the parent directory must exist)" >&2
	exit 2
fi
if [[ -n "${SUPABASE_MANAGER_E2E_PROJECT_ID:-}" || -n "${SUPABASE_MANAGER_E2E_SUPABASE_URL:-}" ]]; then
	echo "capacity acceptance only supports a new disposable project" >&2
	exit 2
fi
if [[ "$report" != /* ]]; then report="$PWD/$report"; fi
export SUPABASE_MANAGER_E2E_CAPACITY_REPORT="$report"
export MANAGER_IMAGE_TAG="${MANAGER_IMAGE_TAG:-capacity-test}"
if [[ -n "${SUPABASE_MANAGER_E2E_UPGRADE_FROM_TAG:-}" ]]; then
	if [[ "$SUPABASE_MANAGER_E2E_UPGRADE_FROM_TAG" == "$MANAGER_IMAGE_TAG" ]]; then
		echo "upgrade requires two different image tags" >&2
		exit 2
	fi
	for tag in "$SUPABASE_MANAGER_E2E_UPGRADE_FROM_TAG" "$MANAGER_IMAGE_TAG"; do
		docker image inspect "supabase-manager:$tag" "supabase-provisioner:$tag" >/dev/null
	done
fi
cd "$root"
exec bash scripts/run-acceptance.sh --capacity

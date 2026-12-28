#!/usr/bin/env bash
set -euo pipefail

# Starts an isolated disposable control plane, runs the real HTTP acceptance,
# and removes only the Compose project it created. No command tracing is used:
# generated credentials never appear in shell output.
repo_root="$(cd "$(dirname "$0")/.." && pwd)"
suite="${1:-regression}"
if [[ $# -gt 1 || ( "$suite" != regression && "$suite" != --capacity && "$suite" != --functions ) ]]; then
	echo "usage: $0 [--capacity|--functions]" >&2
	exit 2
fi
acceptance_root="$(mktemp -d "${TMPDIR:-/tmp}/supabase-manager-acceptance.XXXXXX")"
env_file="$acceptance_root/.env"
compose_project="${SUPABASE_MANAGER_E2E_COMPOSE_PROJECT:-supabase-manager-task10-acceptance-$(date +%s)-$$}"
manager_port="${SUPABASE_MANAGER_E2E_MANAGER_PORT:-18081}"
configuration_project_file="$acceptance_root/configuration-project"
logs_project_file="$acceptance_root/logs-project"
capacity_project_file="$acceptance_root/capacity-project"
project_root="$acceptance_root/projects"

# Shell variables override Compose's --env-file. In particular, never mount
# a host installation's project directory or contact its Nginx Agent.
unset MASTER_ENCRYPTION_KEY PROVISIONER_TOKEN MANAGER_PORT PUBLIC_ORIGIN PROJECT_ROOT
unset ACCEPTANCE_INSPECTOR_FAIL_ONCE NGINX_PROXY_TOKEN
unset MANAGER_BACKUP_SCHEDULE DATABASE_BACKUP_ROOT DATABASE_BACKUP_KEY_FILE
export MANAGER_MODE=standalone NGINX_PROXY_MODE=disabled SECURE_COOKIES=false
export NGINX_PROXY_SOCKET_DIRECTORY="$acceptance_root/nginx-socket"

assert_no_compose_resources() {
	local project="$1"
	local containers networks volumes
	if ! containers="$(docker ps -aq --filter "label=com.docker.compose.project=$project")"; then
		echo "acceptance cleanup cannot enumerate containers for $project" >&2
		return 1
	fi
	if ! networks="$(docker network ls -q --filter "label=com.docker.compose.project=$project")"; then
		echo "acceptance cleanup cannot enumerate networks for $project" >&2
		return 1
	fi
	if ! volumes="$(docker volume ls -q --filter "label=com.docker.compose.project=$project")"; then
		echo "acceptance cleanup cannot enumerate volumes for $project" >&2
		return 1
	fi
	if [[ -n "$containers" || -n "$networks" || -n "$volumes" ]]; then
		echo "expected no existing Compose resources for $project" >&2
		return 1
	fi
}

cleanup() {
	local cleanup_status=0
	if [[ -f "$env_file" ]]; then
		if ! docker compose -p "$compose_project" -f "$repo_root/deploy/docker-compose.yml" --env-file "$env_file" down -v --remove-orphans >/dev/null 2>&1; then
			cleanup_status=1
		fi
	fi
	if ! assert_no_compose_resources "$compose_project"; then
		cleanup_status=1
	fi
	# Runtime-only deletion preserves named volumes. Retain a separate
	# marker for every temporary project until the harness exits.
	local runtime_project_file runtime_project containers networks volumes
	for runtime_project_file in "$configuration_project_file" "$logs_project_file" "$capacity_project_file"; do
		[[ -f "$runtime_project_file" ]] || continue
		if ! runtime_project="$(<"$runtime_project_file")" || [[ ! "$runtime_project" =~ ^supabase-manager-task10-[0-9]+$ ]]; then
			echo "acceptance cleanup refused an invalid runtime project marker" >&2
			cleanup_status=1
			continue
		fi
		containers=""
		networks=""
		volumes=""
		if [[ -n "$runtime_project" ]] && ! containers="$(docker ps -aq --filter "label=com.docker.compose.project=$runtime_project")"; then cleanup_status=1; containers=""; fi
		if [[ -n "$runtime_project" ]] && ! networks="$(docker network ls -q --filter "label=com.docker.compose.project=$runtime_project")"; then cleanup_status=1; networks=""; fi
		if [[ -n "$runtime_project" ]] && ! volumes="$(docker volume ls -q --filter "label=com.docker.compose.project=$runtime_project")"; then cleanup_status=1; volumes=""; fi
		while IFS= read -r container; do
			if [[ -n "$container" ]] && ! docker rm -f "$container" >/dev/null 2>&1; then
				cleanup_status=1
			fi
		done <<<"$containers"
		while IFS= read -r network; do
			if [[ -n "$network" ]] && ! docker network rm "$network" >/dev/null 2>&1; then
				cleanup_status=1
			fi
		done <<<"$networks"
		while IFS= read -r volume; do
			if [[ -n "$volume" ]] && ! docker volume rm "$volume" >/dev/null 2>&1; then
				cleanup_status=1
			fi
		done <<<"$volumes"
		if ! assert_no_compose_resources "$runtime_project"; then
			cleanup_status=1
		fi
	done
	if ! rm -rf "$acceptance_root"; then
		cleanup_status=1
	fi
	return "$cleanup_status"
}
run_acceptance_body() (
	set -euo pipefail
	inspector_fail_once=1
	if [[ "$suite" != regression ]]; then
		inspector_fail_once=0
	fi
	install -m 600 /dev/null "$env_file"
	master_key="$(openssl rand -base64 32)"
	manager_token="$(openssl rand -hex 32)"
	mkdir -p "$project_root" "$NGINX_PROXY_SOCKET_DIRECTORY"
	cat >"$env_file" <<EOF
MASTER_ENCRYPTION_KEY=$master_key
PROVISIONER_TOKEN=$manager_token
MANAGER_MODE=standalone
MANAGER_PORT=127.0.0.1:$manager_port
PUBLIC_ORIGIN=http://127.0.0.1:$manager_port
PROJECT_ROOT=$project_root
ACCEPTANCE_INSPECTOR_FAIL_ONCE=$inspector_fail_once
EOF
	chmod 600 "$env_file"
	unset master_key manager_token

	compose_up_args=(up -d --wait)
	if [[ "${SUPABASE_MANAGER_E2E_BUILD:-1}" == "1" ]]; then
		compose_up_args+=(--build)
	fi
	if [[ "$suite" == --capacity && -n "${SUPABASE_MANAGER_E2E_UPGRADE_FROM_TAG:-}" ]]; then
		MANAGER_IMAGE_TAG="$SUPABASE_MANAGER_E2E_UPGRADE_FROM_TAG" docker compose -p "$compose_project" -f "$repo_root/deploy/docker-compose.yml" --env-file "$env_file" up -d --wait --no-build --pull never
	else
		docker compose -p "$compose_project" -f "$repo_root/deploy/docker-compose.yml" --env-file "$env_file" "${compose_up_args[@]}"
	fi
	export SUPABASE_MANAGER_E2E_URL="http://127.0.0.1:$manager_port"
	if [[ -z "${SUPABASE_MANAGER_E2E_USERNAME:-}" ]]; then
		export SUPABASE_MANAGER_E2E_USERNAME="task10-acceptance-$(date +%s)-$$"
	fi
	if [[ -z "${SUPABASE_MANAGER_E2E_PASSWORD:-}" ]]; then
		export SUPABASE_MANAGER_E2E_PASSWORD="$(openssl rand -hex 32)"
	fi
	export SUPABASE_MANAGER_E2E_COMPOSE_PROJECT="$compose_project"
	export SUPABASE_MANAGER_E2E_PROJECT_ROOT="$project_root"
	if [[ "$suite" == --capacity ]]; then
		export SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE="$capacity_project_file"
		export SUPABASE_MANAGER_E2E_CAPACITY=1
		go test -tags=integration ./tests/integration -run '^TestStandaloneCapacity$' -count=1 -v -timeout 45m
		exit 0
	fi
	if [[ "$suite" == --functions ]]; then
		export SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE="$configuration_project_file"
		export SUPABASE_MANAGER_E2E_DISPOSABLE_FUNCTIONS=1
		go test -tags=integration ./tests/integration -run '^TestStandaloneFunctions$' -count=1 -v -timeout 12m
		exit 0
	fi
	export SUPABASE_MANAGER_E2E_INSPECTOR_FAIL_ONCE=1
	make -C "$repo_root" verify-edge-event-worker
	SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE="$configuration_project_file" \
		go test -tags=integration ./tests/integration -run TestConfigurationReconcile -count=1 -v -timeout 45m
	SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE="$logs_project_file" \
		go test -tags=integration ./tests/integration -run '^TestFunctionLogs$' -count=1 -v -timeout 45m
	go test ./apps/provisioner/internal/runtime -run TestAcceptanceInspectorFailureRestoresPreviousRuntimeAndRecreatesPriorAuth -count=1 -v
)

# Never adopt or tear down an existing Compose project, even on setup errors.
if ! assert_no_compose_resources "$compose_project"; then
	rmdir "$acceptance_root"
	exit 1
fi
finish_acceptance() {
	local status=$?
	trap - EXIT
	if ! cleanup; then
		echo "acceptance cleanup failed" >&2
		if ((status == 0)); then status=1; fi
	fi
	exit "$status"
}
trap finish_acceptance EXIT
trap 'exit 1' HUP INT TERM
run_acceptance_body

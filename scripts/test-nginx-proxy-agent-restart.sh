#!/usr/bin/env bash
# Exercise the actual Agent's Unix socket and on-disk state in a private
# directory. Neither nginx, systemd nor the system certificate store is used.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"
# macOS exports TMPDIR with a trailing slash. Match the normalized path
# produced by the Agent's filepath.Join when comparing symlink targets.
temp_root="${TMPDIR:-/tmp}"
work="$(mktemp -d "${temp_root%/}/sbi-agent.XXXXXXXX")"
agent_pid=""
stop_agent() {
	if [[ -n "$agent_pid" ]]; then
		kill -TERM "$agent_pid" 2>/dev/null || true
		wait "$agent_pid"
		agent_pid=""
	fi
}
cleanup() {
	stop_agent || true
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
go build -o "$work/current" ./apps/nginxproxy/cmd/nginx-proxy-agent
mkdir -p "$work/available" "$work/enabled" "$work/manager/auth"
cat > "$work/runner" <<'RUNNER'
#!/bin/sh
set -eu
case "$*" in
	-t|'reload nginx') echo "$*" >> "$AGENT_TEST_LOG" ;;
	*) exit 1 ;;
esac
RUNNER
chmod 700 "$work/runner"
socket="$work/agent.sock"
credentials="$work/manager/auth/supabase-manager-bee.htpasswd"
site="$work/available/supabase-manager-bee.conf"
link="$work/enabled/supabase-manager-bee.conf"

start_agent() {
	env -i PATH="$PATH" AGENT_TEST_LOG="$work/calls" \
		NGINX_PROXY_SOCKET="$socket" NGINX_PROXY_TOKEN=agent-fixture \
		NGINX_SITES_AVAILABLE="$work/available" NGINX_SITES_ENABLED="$work/enabled" \
		NGINX_AUTH_DIRECTORY="$work/manager/auth" NGINX_CERTIFICATE_FILE="$work/site.pem" \
		NGINX_CERTIFICATE_KEY_FILE="$work/site.key" NGINX_BINARY="$work/runner" \
		SYSTEMCTL_BINARY="$work/runner" "$1" &
	agent_pid=$!
	for ((i=0; i<100; i++)); do
		kill -0 "$agent_pid" 2>/dev/null || return 1
		if [[ "$(curl -s --noproxy '*' --max-time 1 --unix-socket "$socket" -o /dev/null -w '%{http_code}' http://localhost/healthz)" == 204 ]]; then
			return 0
		fi
		sleep 0.05
	done
	echo "isolated Nginx Agent did not start" >&2
	return 1
}
post_site() {
	local code
	code="$(curl -sS --noproxy '*' --max-time 5 --unix-socket "$socket" \
		-H 'Authorization: Bearer agent-fixture' -H 'Content-Type: application/json' \
		--data-binary @- -o /dev/null -w '%{http_code}' "http://localhost/v1/sites/$1")"
	[[ "$code" == 204 ]] || { echo "site $1 returned $code" >&2; exit 1; }
}

start_agent "${AGENT_BASELINE_BINARY:-$work/current}"
post_site apply <<'JSON'
{"slug":"bee","domain":"bee.example.test","apiPort":18001,"studioPort":18002,"studioEnabled":true,"studioUsername":"operator","studioPassword":"standalone-fixture"}
JSON
stop_agent
test "$(readlink "$link")" = "$site"
grep -q '^operator:\$apr1\$' "$credentials"
cp "$credentials" "$work/before.htpasswd"
cp "$site" "$work/before.conf"
chmod 700 "$work/manager" "$work/manager/auth"
start_agent "$work/current"
cmp "$credentials" "$work/before.htpasswd"
cmp "$site" "$work/before.conf"
test "$(readlink "$link")" = "$site"
test -n "$(find "$work/manager" -type d -perm 0711 -print | grep -Fx "$work/manager")"
test -n "$(find "$work/manager/auth" -type d -perm 0755 -print)"
test -n "$(find "$credentials" -type f -perm 0644 -print)"
test "$(cat "$work/calls")" = "$(printf '%s\n' '-t' 'reload nginx')"
post_site remove <<'JSON'
{"slug":"bee"}
JSON
stop_agent
[[ ! -e "$credentials" && ! -e "$site" && ! -L "$link" ]]
test "$(cat "$work/calls")" = "$(printf '%s\n' '-t' 'reload nginx' '-t' 'reload nginx')"
echo "Nginx Agent restart preserved site, link and credentials; directory repair and removal passed"

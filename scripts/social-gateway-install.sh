# Sourced by the installer only when social login is requested.
resolve_social_gateway() {
  SOCIAL_GATEWAY_ORIGIN=$(choose_value SOCIAL_GATEWAY_ORIGIN "$REQUESTED_SOCIAL_ORIGIN" "")
  SOCIAL_GATEWAY_PORT=$(read_env_value SOCIAL_GATEWAY_PORT)
  SOCIAL_GATEWAY_PORT=${SOCIAL_GATEWAY_PORT:-18081}
  [[ "$SOCIAL_GATEWAY_PORT" =~ ^[1-9][0-9]{3,4}$ && "$SOCIAL_GATEWAY_PORT" -le 65535 ]] || die "invalid SOCIAL_GATEWAY_PORT"
  local hostname=${SOCIAL_GATEWAY_ORIGIN#https://}
  [[ "$SOCIAL_GATEWAY_ORIGIN" == https://* && ${#hostname} -le 253 &&
     "$hostname" =~ ^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$ ]] || die "--social-origin requires a public HTTPS hostname without a path or port"
  local manager=${PUBLIC_ORIGIN#*://}
  [[ "$(printf '%s' "${manager%%[:/]*}" | tr '[:upper:]' '[:lower:]')" != "$hostname" ]] || die "social login needs its own hostname"
  [[ "$CERTIFICATE_FILE" =~ ^/[A-Za-z0-9_./-]+$ && "$CERTIFICATE_KEY_FILE" =~ ^/[A-Za-z0-9_./-]+$ ]] || die "invalid social TLS certificate paths"
  openssl x509 -in "$CERTIFICATE_FILE" -noout -checkhost "$hostname" | grep -Fq 'does match certificate' || die "origin certificate must cover $hostname"
  export SOCIAL_GATEWAY_ORIGIN SOCIAL_GATEWAY_PORT
  COMPOSE_FILES+=(-f "$REPOSITORY_ROOT/deploy/docker-compose.social.yml")
  SOCIAL_PEER=""
  if [[ "$MANAGER_MODE" == cluster ]]; then
    [[ ",$HA_APP_SERVICES," == *,auth,* ]] || die "cluster social login requires the auth workload"
    local key value
    [[ $(grep -c '^HA_SOCIAL_MANUAL_LINKING=' "$ENVIRONMENT_FILE" || true) -le 1 ]] || die "duplicate HA_SOCIAL_MANUAL_LINKING"
    HA_SOCIAL_MANUAL_LINKING=$(read_env_value HA_SOCIAL_MANUAL_LINKING)
    HA_SOCIAL_MANUAL_LINKING=${HA_SOCIAL_MANUAL_LINKING:-false}
    [[ "$HA_SOCIAL_MANUAL_LINKING" == true || "$HA_SOCIAL_MANUAL_LINKING" == false ]] || die "invalid HA_SOCIAL_MANUAL_LINKING"
    export HA_SOCIAL_MANUAL_LINKING
    for key in HA_SOCIAL_SERVER_ID HA_SOCIAL_API_ORIGIN HA_SOCIAL_ADMIN_ORIGIN HA_SOCIAL_SITE_ORIGIN; do
      [[ $(grep -c "^$key=" "$ENVIRONMENT_FILE" || true) == 1 ]] || die "set $key exactly once in deploy/.env"
      value=$(read_env_value "$key")
      if [[ "$key" == HA_SOCIAL_SERVER_ID ]]; then
        [[ "$value" =~ ^[a-f0-9]{32}$ ]] || die "invalid HA_SOCIAL_SERVER_ID"
      else
        [[ "$value" =~ ^https://([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$ && "$value" != "$SOCIAL_GATEWAY_ORIGIN" ]] || die "invalid $key"
      fi
      export "$key=$value"
    done
    [[ "$HA_SOCIAL_ADMIN_ORIGIN" != "$HA_SOCIAL_API_ORIGIN" && "$HA_SOCIAL_ADMIN_ORIGIN" != "$HA_SOCIAL_SITE_ORIGIN" && "$HA_SOCIAL_ADMIN_ORIGIN" != "$PUBLIC_ORIGIN" ]] || die "provide a dedicated private Auth admin endpoint"
    SOCIAL_GATEWAY_PEER_PORT=$(read_env_value SOCIAL_GATEWAY_PEER_PORT)
    SOCIAL_GATEWAY_PEER_PORT=${SOCIAL_GATEWAY_PEER_PORT:-18082}
    [[ "$SOCIAL_GATEWAY_PEER_PORT" =~ ^[1-9][0-9]{3,4}$ && "$SOCIAL_GATEWAY_PEER_PORT" -le 65535 && "$SOCIAL_GATEWAY_PEER_PORT" != "$SOCIAL_GATEWAY_PORT" ]] || die "invalid second gateway port"
    export SOCIAL_GATEWAY_PEER_PORT
    SOCIAL_PEER="server 127.0.0.1:$SOCIAL_GATEWAY_PEER_PORT max_fails=1 fail_timeout=5s;"
    COMPOSE_FILES+=(-f "$REPOSITORY_ROOT/deploy/docker-compose.social-ha.yml")
  fi
}

deploy_social_gateway() (
  set -euo pipefail
  local directory=/etc/nginx/sites-enabled
  if [[ "$TEST_MODE" == 1 ]]; then directory="$REPOSITORY_ROOT/deploy/test-sites"; mkdir -p "$directory"; fi
  local file="$directory/supabase-social-gateway.conf"
  local marker='# Managed by Supabase Manager social gateway'
  local hostname=${SOCIAL_GATEWAY_ORIGIN#https://}
  if [[ -L "$file" || ( -e "$file" && "$(head -1 "$file")" != "$marker" ) ]]; then
    die "refusing to replace unmanaged $file"
  fi
  local temp
  temp=$(mktemp -d "$directory/.social.XXXXXX")
  trap 'rm -f "$temp/new" "$temp/previous"; rmdir "$temp"' EXIT
  if [[ -f "$file" ]]; then cp -p "$file" "$temp/previous"; fi
  cat >"$temp/new" <<NGINX
$marker
upstream sbi_social_nodes {
    server 127.0.0.1:$SOCIAL_GATEWAY_PORT max_fails=1 fail_timeout=5s;
    $SOCIAL_PEER
}
limit_req_zone \$binary_remote_addr zone=sbi_social:10m rate=50r/s;
server {
    listen 443 ssl;
    server_name $hostname;
    ssl_certificate $CERTIFICATE_FILE;
    ssl_certificate_key $CERTIFICATE_KEY_FILE;
    access_log off;
    error_log /dev/null;
    client_max_body_size 16k;
    location ~ ^/(wechat|weibo|alipay|taobao|douyin|tiktok)/[^/]+/(authorize|callback|token|userinfo)$ {
        limit_req zone=sbi_social burst=100 nodelay;
        proxy_pass http://sbi_social_nodes;
        proxy_connect_timeout 2s;
        proxy_read_timeout 110s;
        proxy_next_upstream error;
        proxy_next_upstream_tries 2;
        proxy_set_header Host \$host;
        proxy_set_header Authorization \$http_authorization;
        proxy_set_header Cookie "";
    }
    location / { return 404; }
}
NGINX
  chmod 0644 "$temp/new"
  mv "$temp/new" "$file"
  local check
  # Do not replace a working Manager or persist the new origin until nginx
  # has accepted the site. The new Compose settings are exported above.
  if ! check=$(nginx -t 2>&1) || [[ "$check" == *"conflicting server name \"$hostname\""* ]] || ! systemctl reload nginx; then
    if [[ -f "$temp/previous" ]]; then mv "$temp/previous" "$file"; else rm -f "$file"; fi
    printf '%s\n' "$check" >&2
    die "social gateway proxy failed; restored previous site"
  fi
  if ! docker compose "${COMPOSE_FILES[@]}" --env-file "$ENVIRONMENT_FILE" up -d --build --wait; then
    if [[ -f "$temp/previous" ]]; then mv "$temp/previous" "$file"; else rm -f "$file"; fi
    nginx -t && systemctl reload nginx || die "failed to reload previous site; review nginx configuration"
    die "Compose did not become healthy; previous proxy restored. Check container state before retrying."
  fi
  local settings
  settings=$(mktemp "$REPOSITORY_ROOT/deploy/.env.XXXXXX")
  cp "$ENVIRONMENT_FILE" "$settings"
  replace_env_value "$settings" SOCIAL_GATEWAY_ORIGIN "$SOCIAL_GATEWAY_ORIGIN"
  replace_env_value "$settings" SOCIAL_GATEWAY_PORT "$SOCIAL_GATEWAY_PORT"
  mv "$settings" "$ENVIRONMENT_FILE"
)

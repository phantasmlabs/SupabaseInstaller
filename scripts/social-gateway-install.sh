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
  [[ "$MANAGER_MODE" == standalone ]] || die "social login requires standalone mode"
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

#!/usr/bin/env bash
# Optional, one private cache per seat. Never rewires or replaces the upstream.
set -euo pipefail
set +x
usage() {
  cat <<'HELP'
Usage: install-ha-read-cache.sh start --server-id ID --seat a|b|c
         --relation TABLE --secrets-dir PATH [--ttl 2s] [--commerce on|off] [--batch on|off] [--read-pool on|off] [--p6 on|off] [--issuer ISS] [--audience AUD]
       install-ha-read-cache.sh stop --server-id ID --seat a|b|c

TTL must be 1s through 30s.
Start only after explicitly approving the same public rows and columns for
every authenticated user. Provide private redis-url, database-url, jwt-secret
and optionally pg-ca.crt in PATH. Build sbi-ha-read-cache:1 locally first.
Stop removes only the matching proxy. Drain its private alias before stopping.
HELP
}
die() { printf '%s\n' "$*" >&2; exit 1; }
case ${1-} in
  --help|-h) usage; exit 0 ;;
  start|stop) action=$1; shift ;;
  *) usage >&2; exit 1 ;;
esac
server='' seat='' relation='' secrets='' ttl=2s commerce=off batch=off readpool=off p6=off issuer='' audience=''
seen=' '
while (( $# )); do
  [[ $# -ge 2 && -n "$2" && "$2" != --* ]] || die 'missing option value'
  [[ "$seen" != *" $1 "* ]] || die 'duplicate option'
  seen+="$1 "
  case "$action:$1" in
    *:--server-id) server=$2 ;;
    *:--seat) seat=$2 ;;
    start:--relation) relation=$2 ;;
    start:--secrets-dir) secrets=$2 ;;
    start:--read-pool) readpool=$2 ;;
    start:--batch) batch=$2 ;;
    start:--p6) p6=$2 ;;
    start:--commerce) commerce=$2 ;;
    start:--ttl) ttl=$2 ;;
    start:--issuer) issuer=$2 ;;
    start:--audience) audience=$2 ;;
    *) die 'unknown option' ;;
  esac
  shift 2
done
[[ $server =~ ^[0-9a-f]{32}$ && $seat =~ ^[abc]$ ]] || die 'invalid HA server ID or seat'
[[ $commerce == off || ( $commerce == on && $relation == sbi_products ) ]] || die 'invalid commerce mode or relation'
[[ $p6 == off || ( $p6 == on && $commerce == on ) ]] || die 'P6 requires commerce mode'
network="sbi-ha-$server"
alias="read-cache-$seat"
name="$network-$alias"
owner='io.supabase-manager.ha.read-cache'
if [[ $action == stop ]]; then
  # Resolve by labels and name. Only act on the immutable matching ID.
  id=$(docker container ls --all --no-trunc --filter "name=^/${name}$" --filter "label=$owner=$name" --format '{{.ID}}')
  [[ $id =~ ^[0-9a-f]{64}$ ]] || die 'no unique managed cache found'
  docker container stop --time 30 "$id"
  docker container rm "$id"
  exit 0
fi

[[ $ttl =~ ^([1-9]|[12][0-9]|30)s$ ]] || die 'expected TTL in whole seconds from 1s through 30s'
[[ $relation =~ ^[a-z_][a-z0-9_]{0,62}$ ]] || die 'expected a public table name'
[[ $secrets == /* && -d $secrets && ! -L $secrets && $secrets != *[,\"$'\n']* ]] || die 'expected an absolute secret directory'
[[ $(cd "$secrets" && pwd -P) == "$secrets" ]] || die 'secret directory must be canonical'
mounts=()
files=(redis-url database-url jwt-secret pg-ca.crt)
if [[ $batch == on && $commerce == on ]]; then
  files+=(batch-url)
  mounts+=(--env CACHE_BATCH_FILE=/run/cache/batch-url)
elif [[ $batch != off ]]; then
  die 'batch requires commerce mode'
fi
if [[ $readpool == on && $commerce == on ]]; then
  files+=(order-urls)
  mounts+=(--env CACHE_ORDER_REPLICAS_FILE=/run/cache/order-urls --env "CACHE_READ_POOL=http://managed-gateway-$seat:8080")
elif [[ $readpool != off ]]; then
  die 'read pool requires commerce mode'
fi
for file in "${files[@]}"; do
  path=$secrets/$file
  if [[ $file == pg-ca.crt && ! -e $path && ! -L $path ]]; then continue; fi
  [[ -f $path && -s $path && ! -L $path ]] || die "expected a nonempty regular $file"
  if [[ $file != pg-ca.crt ]]; then
    if [[ $(uname -s) == Darwin ]]; then mode=$(stat -f %Lp "$path")
    else mode=$(stat -c %a "$path")
    fi
    [[ $mode =~ ^[46][04]0$ ]] || die "expected a private $file readable by UID or GID 10001"
  fi
  mounts+=(--mount "type=bind,source=$path,target=/run/cache/$file,readonly")
done
# Mirror the Agent's network restrictions. The proxy needs no host listener.
facts=$(docker network inspect --format '{{.Name}} {{.ID}} {{.Internal}} {{.Driver}} {{.Attachable}}' "$network")
read -r actual network_id private driver attachable <<<"$facts"
[[ $actual == "$network" && $network_id =~ ^[0-9a-z]{12,64}$ && $private == true &&
   ( $driver == bridge || ( $driver == overlay && $attachable == true ) ) ]] || die 'expected the internal HA network'
id=$(docker run --detach --pull=never --name "$name" --label "$owner=$name" \
  --network "$network_id" --network-alias "$alias" \
  --read-only --cap-drop=ALL --security-opt=no-new-privileges --user 10001:10001 \
  --restart=unless-stopped --log-driver=local --log-opt=max-size=1m --log-opt=max-file=2 \
  "${mounts[@]}" --env "CACHE_COMMERCE=$commerce" --env "CACHE_P6=$p6" --env "CACHE_NAMESPACE=$server" --env "CACHE_RELATION=$relation" \
  --env "CACHE_ORIGIN=http://managed-gateway-$seat:8080" --env "CACHE_TTL=$ttl" \
  --env "CACHE_ISSUER=$issuer" --env "CACHE_AUDIENCE=$audience" \
  --env CACHE_REDIS_FILE=/run/cache/redis-url --env CACHE_DATABASE_FILE=/run/cache/database-url \
  --env CACHE_JWT_FILE=/run/cache/jwt-secret sbi-ha-read-cache:1)
[[ $id =~ ^[0-9a-f]{64}$ ]] || die 'unexpected container ID'
for ((i=0; i<30; i++)); do
  state=$(docker container inspect --format '{{.State.Health.Status}}' "$id")
  case $state in
    healthy)
      # The liveness endpoint can stay green while LISTEN is disconnected.
      if docker container exec "$id" wget -q -T 2 -O - http://127.0.0.1:9902/metrics |
         grep -Eq '"ready":[[:space:]]*true'; then
        printf 'Private cache is ready at http://%s:8081\n' "$alias"
        exit 0
      fi
      sleep 1 ;;
    starting) sleep 1 ;;
    *) break ;;
  esac
done
die "cache not healthy, keep the old route and inspect $name before stopping it"

#!/usr/bin/env bash
# No host ports, private disposable credentials and three isolated data directories.
set -euo pipefail
set +x
cd "$(dirname "$0")"
if [[ $# != 0 && ( $# != 2 || $1 != --load ) ]];then
  echo "usage: $0 [--load 12:3,96:10,192:10,384:15,768:10,1536:10,12:6]" >&2
  exit 2
fi
image=public.ecr.aws/supabase/postgres:17.6.1.156
network=sbi-shard-$(openssl rand -hex 6)
worker=$(openssl rand -hex 24)
api=$(openssl rand -hex 24)
jwt=$(openssl rand -hex 32)
tmp=
docker network create --internal "$network" >/dev/null
cleanup(){
  if [[ -n ${tmp:-} ]];then rm -f "$tmp/load" "$tmp/out"; rmdir "$tmp" || true;fi
  ids=$(docker ps -aq --filter "label=sbi-shard-run=$network") || return
  if [[ -n $ids ]];then docker rm -fv $ids >/dev/null;fi
  docker network rm "$network" >/dev/null
}
trap cleanup EXIT
for i in 0 1 2;do
  docker run -d --name "$network-$i" --label "sbi-shard-run=$network" --network "$network" --network-alias "shard$i" \
    --tmpfs /tmp:mode=1777 --user root --entrypoint /bin/sh "$image" -ec '
      su-exec postgres initdb -D /tmp/lab --auth-local=trust --auth-host=reject --no-locale -U supabase_admin >/dev/null
      echo "host postgres sbi_worker,authenticator samenet scram-sha-256" >>/tmp/lab/pg_hba.conf
      exec su-exec postgres postgres -D /tmp/lab -k /tmp -c listen_addresses=* -c max_connections=200
    ' >/dev/null
done
sql(){
  local n=$1;shift
  docker exec -i "$network-$n" psql -h /tmp -X -qAt -U supabase_admin postgres -v ON_ERROR_STOP=1 "$@"
}
for i in 0 1 2; do
  for j in {1..30};do if sql "$i" -c 'SELECT 1' >/dev/null 2>&1;then break;fi;sleep 1;done
  sql "$i" -v sbi_commerce_lab=on -v shard="$i" -v worker_password="$worker" <commerce-shard-worker.sql
done
for i in 0 1 2;do
  sql "$i" -v sbi_commerce_lab=on -v api_password="$api" -v worker_password="$worker" <commerce-shard-router.sql
  docker run -d --name "$network-api$i" --label "sbi-shard-run=$network" --network "$network" --network-alias "api$i" \
    -e "PGRST_DB_URI=postgresql://authenticator:$api@shard$i:5432/postgres" -e PGRST_DB_POOL=8 \
    -e PGRST_DB_ANON_ROLE=anon -e PGRST_DB_SCHEMAS=public -e "PGRST_JWT_SECRET=$jwt" postgrest/postgrest:v14.12 >/dev/null
done
sql 0 <commerce-shard-check.sql
sleep 2
docker run --rm -i --network "$network" --label "sbi-shard-run=$network" -e "JWT=$jwt" \
  --entrypoint node supabase/postgres-meta:v0.100.1 - <commerce-shard-check.cjs
buys=0
recovered=0
if [[ $# == 2 ]];then
  tmp=$(mktemp -d)
  arch=$(docker version --format '{{.Server.Arch}}')
  GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -o "$tmp/load" ./commerce-shard-load
  cid=$(docker create --network "$network" --label "sbi-shard-run=$network" -e "JWT=$jwt" --entrypoint /load "$image" "$2")
  docker cp "$tmp/load" "$cid:/load"
  if ! docker start -a "$cid" >"$tmp/out" || [[ $(docker inspect -f '{{.State.ExitCode}}' "$cid") != 0 ]];then
    cat "$tmp/out" >&2
    exit 1
  fi
  read -r buys recovered < <(tail -1 "$tmp/out")
  [[ $buys =~ ^[0-9]+$ && $recovered =~ ^[0-9]+$ ]] || exit 1
  sed '$d' "$tmp/out"
fi
total=0
for i in 0 1 2;do
  audit=$(sql "$i" -c "
    SELECT sum(100000-stock),count(*) FILTER(WHERE 100000-stock<>coalesce(n,0)-2 OR bad)
    FROM sbi_data.products p LEFT JOIN (
      SELECT product,count(*) n,bool_or(amount<>price) bad
      FROM sbi_data.orders JOIN sbi_data.products ON product=sbi_data.products.id GROUP BY product
    ) o ON o.product=p.id")
  [[ $audit =~ ^[0-9]+\|0$ ]] || { echo "unexpected shard $i audit $audit"; exit 1; }
  total=$((total+${audit%|*}))
done
[[ $total == $((buys+recovered+3)) ]] || { echo "unexpected debits $total vs successful responses $buys (+$recovered verified by UUID, +3 probes)"; exit 1; }
echo "Per-shard inventory and amount audit passed ($total debits)"

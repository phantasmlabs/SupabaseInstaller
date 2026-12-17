#!/usr/bin/env bash
# Run only on a quiescent disposable P6 lab with the probe in ab16-client.
set -euo pipefail
test "${SBI_COMMERCE_LAB:-}" = on
test "$(docker network inspect -f '{{.Internal}}' sbi-ab16)" = true
for name in pg-ab16-b pg-ab16-e ab16-client; do
  test -n "$(docker inspect -f '{{with index .NetworkSettings.Networks "sbi-ab16"}}{{.IPAddress}}{{end}}' "$name")"
done
tmp=$(mktemp -d)
paused=''
cleanup(){
 if [[ -n "$paused" ]];then docker unpause "$paused" >/dev/null; fi
 rm -f "$tmp/ack"
 rmdir "$tmp"
}
trap cleanup EXIT
buy(){ docker exec ab16-client /tmp/probe "$1" "$2"; }
for pair in a:b:42:e d:e:43:f;do
 IFS=: read -r primary standby sku digit <<<"$pair"
 id=$(python3 -c 'import uuid;print(str(uuid.uuid4())[:-1])')
 peer=42; other=e; nodes='d e f'
 if [[ $sku == 42 ]];then peer=43; other=f; nodes='a b c';fi
 old=$(./sql "$primary" -Atc "SELECT stock FROM public.sbi_products WHERE id=$sku")
 paused=pg-ab16-$standby
 docker pause "$paused"
 buy "$sku" "$id$digit" >"$tmp/ack" &
 client=$!
 sleep .32
 test "$(./sql "$primary" -Atc "SELECT count(*) FROM pg_stat_activity WHERE usename='sbi_batch_writer' AND state='active' AND wait_event='SyncRep'")" = 1
 buy "$peer" "$id$other"
 kill -0 "$client"
 test ! -s "$tmp/ack"
 docker unpause "$paused"
 paused=''
 wait "$client"
 cat "$tmp/ack"
 buy "$sku" "$id$digit"
 sleep .5
 for n in $nodes;do
  result=$(./sql "$n" -Atc "SELECT (SELECT count(*) FROM public.sbi_orders WHERE id='$id$digit'),$old-stock FROM public.sbi_products WHERE id=$sku")
  echo "$n orders,debit $result"
  test "$result" = '1|1'
 done
done

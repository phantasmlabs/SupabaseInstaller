#!/usr/bin/env bash
# On the idle Docker lab, stop WAL replay only. Synchronous flush stays enabled.
set -euo pipefail
test "${SBI_COMMERCE_LAB:-}" = on
test "$(docker network inspect -f '{{.Internal}}' sbi-ab16)" = true
for n in b c e f;do
 test -n "$(docker inspect -f '{{with index .NetworkSettings.Networks "sbi-ab16"}}{{.IPAddress}}{{end}}' "pg-ab16-$n")"
 test "$(./sql "$n" -Atc "select pg_is_in_recovery() and pg_get_wal_replay_pause_state()='not paused'")" = t
done
paused=()
resume(){
 for n in "${paused[@]}";do ./sql "$n" -Atc 'select pg_wal_replay_resume()' >/dev/null || echo "Resume failed: $n" >&2; done
}
trap resume EXIT
for n in b c e f;do
 paused+=("$n")
 ./sql "$n" -Atc 'select pg_wal_replay_pause()' >/dev/null
done
sleep 6
for n in b c e f;do
 test "$(./sql "$n" -Atc 'select pg_get_wal_replay_pause_state()')" = paused
done
counts(){
 for path in metrics metrics/1;do
  docker exec cache0 wget -qO- "http://127.0.0.1:9902/$path"|python3 -c 'import sys,json;m=json.load(sys.stdin);print(m["replicas"]["primary_reads"],m["guard_retries"])'
 done
}
before=$(counts)
docker exec ab16-client /tmp/probe read
after=$(counts)
echo "$before -> $after"
python3 - "$before" "$after" <<'PY'
import sys
before,after=([int(x) for x in m.split()] for m in sys.argv[1:])
if not (after[0]>before[0] and after[2]>before[2]):
    raise SystemExit("Expected both order readers to fall back")
PY
resume
trap - EXIT
for n in b c e f; do
 test "$(./sql "$n" -Atc 'select pg_get_wal_replay_pause_state()')" = 'not paused'
done
sleep 6
docker exec ab16-client /tmp/probe read
counts

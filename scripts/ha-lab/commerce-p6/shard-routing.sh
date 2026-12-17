#!/usr/bin/env bash
# After all other tests, on idle P0 fixtures with no unrelated writes.
set -euo pipefail
test "${SBI_COMMERCE_LAB:-}" = on
test "$(docker network inspect -f '{{.Internal}}' sbi-ab16)" = true
test -n "$(docker inspect -f '{{with index .NetworkSettings.Networks "sbi-ab16"}}{{.IPAddress}}{{end}}' ab16-client)"
test ! -e routing.jsonl
lab=$(cd "$(dirname "$0")" && pwd)
audit() {
 ./sql a -XAtq -v sbi_commerce_lab=on -v shard=0 <"$lab/shard-audit.sql"
 ./sql d -XAtq -v sbi_commerce_lab=on -v shard=1 <"$lab/shard-audit.sql"
}
audit >routing.before
for mode in off on on off;do
 docker exec -e SPLIT=1 -e AFFINITY=on -e SHARD_UUID=on -e SHARD_WRITE_AFFINITY="$mode" ab16-client /tmp/route-client 1536 10 0 "route-$mode" >>routing.jsonl
done
audit >routing.after
python3 - <<'PY'
import json
from pathlib import Path
from statistics import mean
def receipts(file):
    records = Path(file).read_text().splitlines()
    assert len(records)==8
    for i in (0,4):
        assert records[i]==records[i+1] and records[i].endswith('|0')
        assert sorted(v.split('|')[2] for v in records[i+2:i+4])==['async','sync']
    return sum(int(records[i].split('|')[0]) for i in (0,4))
rows=list(map(json.loads,open('routing.jsonl')))
assert len(rows)==4 and receipts('routing.after')-receipts('routing.before')==sum(r['ok'][2] for r in rows)
for mode in ['off','on']:
    group=[r for r in rows if r['seat']=='route-'+mode]
    print(mode,mean(r['rps'] for r in group),mean(r['p95us'] for r in group)/1000,sum(r['failed'] for r in group))
PY

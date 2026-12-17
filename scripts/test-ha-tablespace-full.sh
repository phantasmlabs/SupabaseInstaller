#!/usr/bin/env bash
# Only the disposable 8 MiB tmpfs is exhausted, never a host mount or PGDATA.
set -euo pipefail
cd "$(dirname "$0")/.."
python3 -I -B -c 'import sys; sys.path.insert(0, "scripts/ha-lab"); from fixture import check_local_engine; check_local_engine()'
docker run --rm -i --pull=never --network none --user postgres --cap-drop ALL \
  --security-opt no-new-privileges --memory 384m --tmpfs /fault:rw,nosuid,nodev,noexec,size=8m,mode=1777 \
  --entrypoint /bin/sh public.ecr.aws/supabase/postgres:17.6.1.156 -eu <<'LAB'
export PGDATA=/tmp/db PGHOST=/tmp LC_ALL=C
mkdir -m 700 /fault/data
initdb --no-locale -A trust >/dev/null
pg_ctl -o "-k /tmp -c shared_buffers=32MB" -l /tmp/postgres.log -w start
sql() { psql -XqAt -v ON_ERROR_STOP=1 -v VERBOSITY=verbose -c "$1"; }
sql "CREATE TABLESPACE bounded LOCATION '/fault/data'"
sql "CREATE TABLE ledger(id int primary key, payload text) TABLESPACE bounded"
sql "INSERT INTO ledger VALUES (1,'before')"
dd if=/dev/zero of=/fault/reservation bs=1024 count=7680 2>/dev/null
if sql "INSERT INTO ledger SELECT id,repeat(md5(id::text),48) FROM generate_series(2,3000) id" 2>/tmp/error; then
  echo "Expected the bounded tablespace to run out of space" >&2
  exit 1
fi
grep '53100:' /tmp/error
: >/fault/reservation
test "$(sql 'SELECT count(*) FROM ledger')" = 1
sql "INSERT INTO ledger VALUES (2,'after')"
pg_ctl -o "-k /tmp -c shared_buffers=32MB" -l /tmp/postgres.log -m fast -w restart
test "$(sql 'SELECT string_agg(payload,chr(44) ORDER BY id) FROM ledger')" = before,after
pg_ctl -m fast -w stop
echo 'Disk full rejected the transaction, prior and subsequent writes survived restart'
LAB

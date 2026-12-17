"""V3 planned moves. Compare frozen postgres tables before reopening writes.

Covers stored ordinary tables (including partition leaves, auth and storage).
Internal Realtime state, system catalogs, temporary and extension-owned
relations are excluded. WAL lineage, not the row digest, protects sequences,
DDL and other databases. Unlogged application tables cannot be migrated.
"""
import json
import re

import core_pg
import db_promote
from compute import require


# Keep all row values in PostgreSQL. A binary composite includes type IDs and
# field lengths. Sort fixed-size hashes, retaining duplicates and limiting the
# size of each bytea aggregate, even for large tables. Fail on missing send
# functions rather than silently dropping columns.
_QUERY = r"""
BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL search_path = pg_catalog;
SET LOCAL row_security = off;
SET LOCAL statement_timeout = '15min';
SET LOCAL lock_timeout = '5s';
DO $audit$
DECLARE
  tab record;
  item jsonb;
  ledger jsonb := '{}';
BEGIN
  IF pg_is_in_recovery() OR current_setting('fsync') <> 'on'
     OR current_setting('full_page_writes') <> 'on'
     OR current_setting('synchronous_commit') NOT IN ('on','remote_apply')
     OR EXISTS (SELECT FROM pg_prepared_xacts) THEN
    RAISE EXCEPTION 'unsafe migration snapshot';
  END IF;
  FOR tab IN
    SELECT c.oid, n.nspname, c.relname, c.relpersistence
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE c.relkind='r' AND c.relpersistence <> 't'
      AND n.nspname !~ '^pg_' AND n.nspname NOT IN ('information_schema','realtime','_realtime')
      AND NOT EXISTS (SELECT FROM pg_depend d WHERE d.classid='pg_class'::regclass
                      AND d.objid=c.oid AND d.deptype='e')
    ORDER BY c.oid
  LOOP
    IF tab.relpersistence <> 'p' THEN
      RAISE EXCEPTION 'unlogged application table';
    END IF;
    EXECUTE format($q$
      WITH hashes AS (
        SELECT sha256(record_send(r.*)) AS h FROM ONLY %I.%I AS r
      ), numbered AS (
        SELECT h, (row_number() OVER (ORDER BY h)-1)/8192 AS part FROM hashes
      ), chunks AS (
        SELECT part, count(*) AS n, sha256(string_agg(h, ''::bytea ORDER BY h)) AS digest
        FROM numbered GROUP BY part
      )
      SELECT jsonb_build_object('rows',coalesce(sum(n),0),
        'digest',encode(sha256(coalesce(string_agg(digest,''::bytea ORDER BY part),''::bytea)),'hex'))
      FROM chunks
    $q$,tab.nspname,tab.relname) INTO item;
    ledger := ledger || jsonb_build_object(tab.oid::text,item);
  END LOOP;
  PERFORM set_config('sbi.audit',ledger::text,true);
END
$audit$;
WITH pos AS MATERIALIZED (SELECT pg_current_wal_flush_lsn() AS lsn),
stamp AS (SELECT lsn,left(pg_walfile_name(lsn),8) AS t FROM pos)
SELECT json_build_object('system',(pg_control_system()).system_identifier::text,
  'timeline',t,'flush',lsn,'tables',current_setting('sbi.audit')::jsonb,
  'history',pg_read_file('pg_wal/' || t || '.history',0,1048576,true))
FROM stamp;
COMMIT;
"""


def _validate(data):
    require(isinstance(data, dict) and isinstance(data.get("system"), str)
            and re.fullmatch("[1-9][0-9]{0,19}",data["system"])
            and type(data.get("timeline")) is int and 0 < data["timeline"] < 2**32,
            "invalid audit identity")
    flush = db_promote._lsn(data.get("flush"))
    parent = data.get("parent")
    if data["timeline"] > 1:
        require(isinstance(parent,list) and len(parent)==2 and type(parent[0]) is int
                and 0 < parent[0] < data["timeline"] and db_promote._lsn(parent[1]) <= flush,
                "invalid timeline ancestry")
    else:
        require(parent is None,"unexpected timeline parent")
    require(isinstance(data.get("tables"),dict),"missing audit ledger")
    for oid, item in data["tables"].items():
        require(isinstance(oid,str) and re.fullmatch("[1-9][0-9]{0,9}",oid)
                and isinstance(item,dict) and type(item.get("rows")) is int and item["rows"] >= 0
                and isinstance(item.get("digest"),str) and re.fullmatch("[a-f0-9]{64}",item["digest"]),
                "invalid table evidence")


def snapshot(call, record, primary):
    def audit_call(*args,body):
        return call(*args,body=body,timeout=930)
    data = json.loads(core_pg.sql(audit_call, primary, "supabase_admin", _QUERY))
    require(data["system"] == record["database"]["replication"]["identity"]["system"],
            "unexpected database system")
    data["timeline"] = int(data["timeline"],16)
    history = data.pop("history")
    data["parent"] = None
    if history:
        entries = [line.split() for line in history.splitlines()
                   if line.strip() and not line.lstrip().startswith("#")]
        require(entries and len(entries[-1]) >= 2, "missing WAL ancestry")
        data["parent"] = [int(entries[-1][0]), entries[-1][1]]
    _validate(data)
    return data


def verify(before, after):
    _validate(before)
    _validate(after)
    parent = after["parent"]
    require(before["system"] == after["system"] and parent and parent[0] == before["timeline"]
            and db_promote._lsn(parent[1]) >= db_promote._lsn(before["flush"]),
            "migration WAL lineage broken")
    require(before["tables"] == after["tables"], "migration row counts or contents changed")
    return True

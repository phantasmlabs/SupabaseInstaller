"""A short, transaction-owned DML barrier. Never change roles, HBA or workloads."""
import json

from compute import require
import core_pg
import v3_recovery as recovery

# Acquire in OID order. ONLY also locks each partition independently. Do not
# interpolate relation names, project fields or credentials from the caller.
BARRIER = """
SET transaction_timeout = '30s';
SET idle_in_transaction_session_timeout = '10s';
SET lock_timeout = '5s';
BEGIN;
SET LOCAL search_path = pg_catalog;
DO $cut$
DECLARE t record;
BEGIN
  IF pg_is_in_recovery() OR EXISTS (SELECT FROM pg_prepared_xacts) THEN
    RAISE EXCEPTION 'unstable writer';
  END IF;
  FOR t IN SELECT c.oid, n.nspname, c.relname FROM pg_class c
      JOIN pg_namespace n ON n.oid=c.relnamespace
      WHERE c.relkind IN ('r','p') AND c.relpersistence <> 't'
        AND n.nspname NOT IN ('pg_catalog','information_schema','pg_toast')
      ORDER BY c.oid
  LOOP
    EXECUTE format('LOCK TABLE ONLY %I.%I IN SHARE MODE', t.nspname, t.relname);
  END LOOP;
END $cut$;
SET LOCAL transaction_read_only = on;
RESET search_path;
"""
# Recheck the complete relation set in the very statement taking the cut.
PROOF = """
 WHERE NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'
 AND NOT EXISTS (SELECT FROM pg_prepared_xacts)
 AND 2=(SELECT count(*) FROM pg_class WHERE relkind='r' AND relpersistence='p'
        AND oid IN ('storage.objects'::regclass,'storage.buckets'::regclass))
 AND NOT EXISTS (
   SELECT FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
   WHERE c.relkind IN ('r','p') AND c.relpersistence <> 't'
     AND n.nspname NOT IN ('pg_catalog','information_schema','pg_toast')
     AND NOT EXISTS (SELECT FROM pg_locks l WHERE l.pid=pg_backend_pid()
       AND l.locktype='relation' AND l.relation=c.oid AND l.granted AND l.mode='ShareLock'));
ROLLBACK;
SELECT 'released';
"""


def coordinated_time(call,writer,statement,before):
    # The independently pinned expression only runs AFTER switching to read-only.
    sql = BARRIER+"SELECT json_build_array(("+recovery.CLOCK+"),"+statement+")"+PROOF
    raw = core_pg.sql(call,writer,"supabase_admin",sql)
    result,sep,marker = raw.rpartition("\n")
    require(sep and marker=="released","missing rollback or lock proof")
    target,inventory = json.loads(result)
    require(before==inventory,"catalog changed at the write barrier")
    recovery.utc(target)
    return target

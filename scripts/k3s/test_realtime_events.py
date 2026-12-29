"""Focused RPC contract test using only a throwaway, networkless PostgreSQL."""
import json
import os
import subprocess
import unittest

import realtime_events as events


class EventLog(unittest.TestCase):
    @unittest.skipUnless(os.getenv("SBI_LOCAL_RPC_SQL")=="1","opt in to a local, temporary PostgreSQL")
    def test_recipient_cursor_and_privilege_proof(self):
        a="00000000-0000-4000-8000-000000000001"
        b="00000000-0000-4000-8000-000000000002"
        entry="11111111-1111-4111-8111-111111111111"
        sql=f"""
CREATE ROLE anon;
CREATE ROLE authenticated;
CREATE ROLE service_role;
CREATE ROLE supabase_admin SUPERUSER;
SET ROLE supabase_admin;
CREATE SCHEMA auth;
CREATE FUNCTION auth.uid() RETURNS uuid LANGUAGE sql STABLE AS
  $$SELECT current_setting('request.jwt.claim.sub',true)::uuid$$;
GRANT USAGE ON SCHEMA auth TO authenticated;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO postgres,anon,authenticated,service_role;
BEGIN;
SET LOCAL search_path=pg_catalog;
{events.DDL.read_text()}
SELECT {events.access_sql()};
COMMIT;
SET ROLE service_role;
SELECT public.sbi_publish_event('{a}','{entry}','order','{{"total":17}}');
SELECT public.sbi_publish_event('{a}','{entry}','order','{{"total":17}}');
SELECT public.sbi_publish_event('{b}','{entry}','order','{{"total":42}}');
DO $$BEGIN
  PERFORM public.sbi_publish_event('{a}','{entry}','order','{{"total":42}}');
  RAISE EXCEPTION 'accepted conflicting payload';
EXCEPTION WHEN unique_violation THEN NULL; END$$;
SET ROLE authenticated;
SET request.jwt.claim.sub='{a}';
SELECT payload->>'total' FROM public.sbi_read_events('{a}');
SELECT count(*) FROM sbi_event_log.events;
SELECT count(*) FROM public.sbi_read_events('{a}','1','{entry}');
DO $$BEGIN
  PERFORM public.sbi_read_events('{b}');
  RAISE EXCEPTION 'accepted a different recipient';
EXCEPTION WHEN invalid_parameter_value THEN NULL; END$$;
DO $$BEGIN
  PERFORM public.sbi_read_events('{a}','1','{b}');
  RAISE EXCEPTION 'accepted a cursor from another history';
EXCEPTION WHEN invalid_parameter_value THEN NULL; END$$;
SET ROLE supabase_admin;
BEGIN;
GRANT EXECUTE ON FUNCTION public.sbi_read_events(uuid,text,uuid,integer) TO postgres;
SELECT {events.access_sql()};
ROLLBACK;
BEGIN;
GRANT EXECUTE ON FUNCTION public.sbi_publish_event(uuid,uuid,text,jsonb) TO authenticated;
SELECT {events.access_sql()};
ROLLBACK;
SELECT {events.inventory()};
ALTER POLICY recipient_only ON sbi_event_log.events USING (true);
SELECT {events.access_sql()};
"""
        script="""set -eu
export PGDATA=/tmp/pg
initdb --no-locale --encoding=UTF8 --auth-local=peer --auth-host=scram-sha-256 >/dev/null
pg_ctl -l /tmp/pg.log -o "-k /tmp -c listen_addresses=''" -w start >/dev/null
psql -XAtq -h /tmp -v ON_ERROR_STOP=1 postgres
"""
        result=subprocess.run(["docker","run","--rm","--pull=never","-i","--network=none",
            "--read-only","--user=postgres","--tmpfs=/tmp:rw,nosuid,nodev,size=128m,mode=1777",
            "--tmpfs=/var/lib/postgresql/data:rw,nosuid,nodev,size=1m","--entrypoint=sh","postgres:16",
            "-ec",script],input=sql,text=True,capture_output=True,timeout=40)
        self.assertEqual(result.returncode,0,result.stderr[-600:])
        rows=result.stdout.splitlines()
        self.assertEqual(rows[:-2],["t","1","1","1","17","1","0","f","f"])
        self.assertEqual(rows[-1],"f")
        inventory=json.loads(rows[-2])
        self.assertEqual(inventory["events"],2)
        self.assertTrue(inventory["valid"] and inventory["access"])

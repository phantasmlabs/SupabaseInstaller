-- Install on the writable postgres database as supabase_admin. The function
-- arrives on all physical standbys through WAL, including later promotions.
BEGIN;
SET LOCAL lock_timeout = '3s';
SET LOCAL search_path = pg_catalog;
DO $check$
BEGIN
  IF current_database() <> 'postgres' OR current_user <> 'supabase_admin'
     OR pg_is_in_recovery() THEN
    RAISE EXCEPTION 'Expected writable postgres as supabase_admin';
  END IF;
  IF EXISTS (SELECT FROM pg_namespace WHERE nspname='sbi_read_guard'
             AND nspowner <> current_user::regrole) OR EXISTS (
    SELECT FROM pg_proc WHERE oid IN (to_regprocedure('public.sbi_replica_health()'),
                                       to_regprocedure('sbi_read_guard.require_fresh_replica()'))
    AND (proowner <> current_user::regrole OR obj_description(oid, 'pg_proc') IS DISTINCT FROM 'sbi-read-guard-v1')
  ) THEN
    RAISE EXCEPTION 'Conflicting objects for replica admission';
  END IF;
END
$check$;

CREATE SCHEMA IF NOT EXISTS sbi_read_guard;
REVOKE ALL ON SCHEMA sbi_read_guard FROM PUBLIC, anon, authenticated, service_role;
GRANT USAGE ON SCHEMA sbi_read_guard TO anon, authenticated, service_role;

-- Called inside the same transaction as each request. An already-open
-- PostgREST connection must stop serving immediately after promotion or pause.
-- Do not use the last transaction timestamp by itself: idle writers can be
-- completely caught up. Require a recent sender/receiver exchange instead.
CREATE OR REPLACE FUNCTION sbi_read_guard.require_fresh_replica()
RETURNS void LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog AS $guard$
DECLARE
  sample record;
  checked_at timestamptz;
  replay pg_lsn;
BEGIN
  IF NOT pg_is_in_recovery() OR current_setting('transaction_read_only') <> 'on'
     OR coalesce(current_setting('request.method', true), '') NOT IN ('GET','HEAD') THEN
    RAISE SQLSTATE 'PT503' USING MESSAGE='Replica read unavailable';
  END IF;

  SELECT latest_end_lsn, flushed_lsn, last_msg_send_time, last_msg_receipt_time
    INTO sample
    FROM pg_stat_wal_receiver
    WHERE status='streaming' AND sender_host IN ('pg-a','pg-b','pg-c')
      AND sender_port=5432 AND received_tli > 0
      AND 'sslmode=verify-full'=ANY(string_to_array(conninfo, ' '));
  replay := pg_last_wal_replay_lsn();
  checked_at := clock_timestamp();
  IF (sample.last_msg_send_time BETWEEN checked_at - interval '5 seconds' AND checked_at + interval '1 second'
      AND sample.last_msg_receipt_time BETWEEN checked_at - interval '5 seconds' AND checked_at
      AND sample.latest_end_lsn > '0/0'::pg_lsn AND sample.flushed_lsn > '0/0'::pg_lsn
      AND replay > '0/0'::pg_lsn
      AND pg_wal_lsn_diff(greatest(sample.latest_end_lsn, sample.flushed_lsn), replay) <= 262144
      -- Small commits can sit behind a stalled replay for minutes even
      -- while the receiver keeps getting fresh WAL. Bound that case too.
      AND (replay >= greatest(sample.latest_end_lsn, sample.flushed_lsn)
           OR pg_last_xact_replay_timestamp() BETWEEN checked_at - interval '5 seconds'
                                                  AND checked_at + interval '1 second')
      AND pg_get_wal_replay_pause_state()='not paused'
      AND pg_is_in_recovery()) IS NOT TRUE THEN
    RAISE SQLSTATE 'PT503' USING MESSAGE='Replica read unavailable';
  END IF;
EXCEPTION WHEN object_not_in_prerequisite_state THEN
  -- Promotion can race the pause-state lookup.
  RAISE SQLSTATE 'PT503' USING MESSAGE='Replica read unavailable';
END
$guard$;
COMMENT ON FUNCTION sbi_read_guard.require_fresh_replica() IS 'sbi-read-guard-v1';
REVOKE ALL ON FUNCTION sbi_read_guard.require_fresh_replica() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sbi_read_guard.require_fresh_replica() TO anon, authenticated, service_role;

-- The RPC is deliberately harmless on its own. Only the reader instance
-- runs the admission hook before invoking it. No role or WAL data is exposed.
CREATE OR REPLACE FUNCTION public.sbi_replica_health()
RETURNS boolean LANGUAGE sql STABLE SECURITY INVOKER
SET search_path = pg_catalog AS 'SELECT true';
COMMENT ON FUNCTION public.sbi_replica_health() IS 'sbi-read-guard-v1';
REVOKE ALL ON FUNCTION public.sbi_replica_health() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.sbi_replica_health() TO anon, authenticated, service_role;
NOTIFY pgrst,'reload schema';
COMMIT;

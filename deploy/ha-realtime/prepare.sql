-- Template only. Render with scripts/render-ha-realtime-prepare.py before use.
-- Existing tenants require an explicit migration. Never replace their data.
\set ON_ERROR_STOP on
BEGIN;
DO $$
BEGIN
  IF current_database() <> 'postgres' OR pg_is_in_recovery()
    OR current_setting('wal_level') <> 'logical'
    OR to_regclass('_realtime.tenants') IS NOT NULL
    OR EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
               WHERE n.nspname IN ('_realtime','realtime')) THEN
    RAISE EXCEPTION 'A fresh writable HA project with logical WAL is required';
  END IF;
END $$;
CREATE ROLE ha_realtime LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE REPLICATION NOBYPASSRLS;
SET LOCAL password_encryption='scram-sha-256';
\password ha_realtime
GRANT CONNECT, CREATE ON DATABASE postgres TO ha_realtime;
-- PG17 checks this privilege when creating the CDC list_changes function.
GRANT SET ON PARAMETER log_min_messages TO ha_realtime;
GRANT anon, authenticated TO ha_realtime;
GRANT USAGE ON SCHEMA auth, extensions TO ha_realtime;
CREATE SCHEMA IF NOT EXISTS _realtime;
CREATE SCHEMA IF NOT EXISTS realtime;
ALTER SCHEMA _realtime OWNER TO ha_realtime;
ALTER SCHEMA realtime OWNER TO ha_realtime;
DO $$ BEGIN RAISE EXCEPTION 'Render the pinned PG17 tenant dump first'; END $$;
GRANT USAGE, CREATE ON SCHEMA realtime TO ha_realtime;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA realtime TO ha_realtime;
GRANT SELECT ON realtime.schema_migrations TO ha_realtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON realtime.subscription, realtime.messages TO ha_realtime;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA realtime TO ha_realtime;
CREATE SCHEMA ha_realtime_guard;
REVOKE ALL ON SCHEMA ha_realtime_guard FROM PUBLIC;
CREATE TABLE ha_realtime_guard.identity (
  singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
  fingerprint text NOT NULL CHECK(fingerprint ~ '^[a-f0-9]{64}$')
);
REVOKE ALL ON ha_realtime_guard.identity FROM PUBLIC;
GRANT USAGE ON SCHEMA ha_realtime_guard TO ha_realtime;
GRANT SELECT, INSERT (fingerprint) ON ha_realtime_guard.identity TO ha_realtime;
DO $$
BEGIN
  IF NOT EXISTS (SELECT FROM pg_publication WHERE pubname='supabase_realtime') THEN
    CREATE PUBLICATION supabase_realtime;
  END IF;
END $$;
COMMIT;

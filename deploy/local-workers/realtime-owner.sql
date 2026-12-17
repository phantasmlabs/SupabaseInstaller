-- Realtime v2.177.1 tenant migration 20240401105812, executed once by
-- the database owner. No ability to delegate roles is given to the app.
BEGIN;
LOCK TABLE realtime.schema_migrations IN EXCLUSIVE MODE;
DO $$
BEGIN
  IF NOT EXISTS (SELECT FROM realtime.schema_migrations WHERE version = 20240401105812) THEN
    GRANT USAGE, CREATE ON SCHEMA realtime TO supabase_realtime_admin;
    GRANT ALL ON ALL TABLES IN SCHEMA realtime TO supabase_realtime_admin;
    GRANT ALL ON ALL SEQUENCES IN SCHEMA realtime TO supabase_realtime_admin;
    GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA realtime TO supabase_realtime_admin;
    ALTER TABLE realtime.channels OWNER TO supabase_realtime_admin;
    ALTER TABLE realtime.broadcasts OWNER TO supabase_realtime_admin;
    ALTER TABLE realtime.presences OWNER TO supabase_realtime_admin;
    ALTER FUNCTION realtime.channel_name() OWNER TO supabase_realtime_admin;
    IF NOT pg_has_role('postgres','supabase_realtime_admin','member') THEN
      RAISE EXCEPTION 'Database owner membership required';
    END IF;
    INSERT INTO realtime.schema_migrations(version,inserted_at) VALUES (20240401105812,now());
  END IF;
END $$;
COMMIT;

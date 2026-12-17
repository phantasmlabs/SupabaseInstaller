BEGIN;
LOCK TABLE realtime.schema_migrations IN EXCLUSIVE MODE;
-- Migration 20260914120000 targets postgres only, already the cluster owner.
ALTER DEFAULT PRIVILEGES FOR ROLE supabase_admin IN SCHEMA realtime
  GRANT INSERT, SELECT ON TABLES TO postgres WITH GRANT OPTION;
GRANT INSERT, SELECT ON realtime.messages TO postgres WITH GRANT OPTION;
INSERT INTO realtime.schema_migrations(version,inserted_at)
VALUES(20260914120000,now()) ON CONFLICT DO NOTHING;
COMMIT;

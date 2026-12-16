-- Apply once with psql on the writable project database. Never pass the
-- scheduler password on the command line or grant this login to the job.
\set ON_ERROR_STOP on
BEGIN;
DO $$
BEGIN
  IF current_database() <> 'postgres' OR pg_is_in_recovery() THEN
    RAISE EXCEPTION 'Use the writable postgres database';
  END IF;
END $$;
CREATE ROLE ha_job_scheduler LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
SET LOCAL password_encryption='scram-sha-256';
\password ha_job_scheduler
GRANT CONNECT ON DATABASE postgres TO ha_job_scheduler;
COMMIT;

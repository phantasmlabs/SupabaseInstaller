-- Install once as an administrator in the scheduler database.
-- Provision ha_job_scheduler separately as a dedicated LOGIN role.
BEGIN;
CREATE SCHEMA ha_jobs;
REVOKE ALL ON SCHEMA ha_jobs FROM PUBLIC;
CREATE TABLE ha_jobs.claims (
  job text NOT NULL,
  run_id text NOT NULL,
  claimed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (job, run_id)
);
REVOKE ALL ON ha_jobs.claims FROM PUBLIC;
GRANT USAGE ON SCHEMA ha_jobs TO ha_job_scheduler;
GRANT INSERT (job, run_id), SELECT (job, run_id) ON ha_jobs.claims TO ha_job_scheduler;
COMMIT;

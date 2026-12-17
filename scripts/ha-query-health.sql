-- psql -X -f scripts/ha-query-health.sql on each PostgreSQL 15+ node.
-- Local cumulative statistics. No query text, JWT claims or bind values.
\set ON_ERROR_STOP on
BEGIN READ ONLY;
SET LOCAL search_path = pg_catalog;
SET LOCAL statement_timeout = '5s';
SET LOCAL lock_timeout = '500ms';

SELECT statement_timestamp() AS sampled_at, pg_is_in_recovery() AS standby, stats_reset
FROM pg_stat_database WHERE datname = current_database();

-- In-flight queries are useful even without pg_stat_statements.
SELECT query_id, wait_event_type, wait_event, count(*) AS active,
       max(statement_timestamp() - query_start) AS oldest
FROM pg_stat_activity
WHERE datname = current_database() AND state = 'active'
  AND pid <> pg_backend_pid() AND backend_type = 'client backend'
GROUP BY query_id, wait_event_type, wait_event
ORDER BY oldest DESC LIMIT 20;

-- Use the installed extension's schema, never search_path or an extension
-- lookalike. Skip when the view cannot collect statistics on this server.
SELECT coalesce((
  SELECT n.nspname FROM pg_extension e
  JOIN pg_namespace n ON n.oid = e.extnamespace
  JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = 'pg_stat_statements'
  JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.objid = c.oid
    AND d.refclassid = 'pg_extension'::regclass AND d.refobjid = e.oid AND d.deptype = 'e'
  WHERE e.extname = 'pg_stat_statements'
    AND has_schema_privilege(n.oid,'USAGE') AND has_table_privilege(c.oid,'SELECT')
    AND current_setting('pg_stat_statements.track', true) IN ('top','all')
), '') AS stats_schema \gset
SELECT :'stats_schema' <> '' AS has_stats \gset
\if :has_stats
SELECT queryid, calls, round(total_exec_time::numeric, 2) AS total_ms,
       round(mean_exec_time::numeric, 3) AS mean_ms,
       round(max_exec_time::numeric, 3) AS max_ms,
       rows, shared_blks_hit, shared_blks_read, temp_blks_written
FROM :"stats_schema".pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND queryid IS NOT NULL AND calls > 0
ORDER BY total_exec_time DESC LIMIT 20;
\else
\echo pg_stat_statements unavailable or disabled. Historical query timing skipped.
\endif

SELECT schemaname, relname, seq_scan, seq_tup_read, idx_scan, n_live_tup,
       n_dead_tup, n_tup_upd, n_tup_hot_upd,
       round(100.0 * n_tup_hot_upd / nullif(n_tup_upd, 0), 1) AS hot_pct,
       greatest(last_analyze, last_autoanalyze) AS analyzed_at
FROM pg_stat_user_tables
ORDER BY seq_tup_read DESC, n_tup_upd DESC LIMIT 30;

SELECT s.schemaname, s.relname, s.indexrelname, i.indisvalid, i.indisunique,
       s.idx_scan, s.idx_tup_read, s.idx_tup_fetch
FROM pg_stat_user_indexes s JOIN pg_index i ON i.indexrelid = s.indexrelid
ORDER BY i.indisvalid, s.idx_tup_read DESC LIMIT 50;
ROLLBACK;

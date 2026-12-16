-- Explicitly opt in a shared, non-RLS, public table whose content and
-- representation are identical for every authenticated user. Install as the
-- lab superuser with psql -X -v relation=sbi_products -v mutable=stock -v listener=sbi_cache_watcher.
-- The watcher uses LISTEN on a dedicated connection to this database.
\set ON_ERROR_STOP on
\if :{?listener}
\else
\set listener sbi_cache_watcher
\endif
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '15s';
SET LOCAL sbi.cache_relation = :'relation';
SET LOCAL sbi.cache_mutable = :'mutable';
SET LOCAL sbi.cache_listener = :'listener';
DO $pre$
DECLARE
    rel text := current_setting('sbi.cache_relation');
    col text := current_setting('sbi.cache_mutable');
BEGIN
    IF NOT (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)
       OR pg_is_in_recovery() OR current_database() <> 'postgres'
       OR rel !~ '^[a-z_][a-z0-9_]{0,62}$' OR col !~ '^[a-z_][a-z0-9_]{0,62}$'
       OR col IN ('id','category') THEN
        RAISE EXCEPTION 'Expected a lab writer, a public relation and a non-key mutable column';
    END IF;
    IF NOT EXISTS (SELECT FROM pg_roles
                   WHERE rolname = current_setting('sbi.cache_listener') AND rolcanlogin
                     AND NOT rolsuper AND NOT rolcreaterole AND NOT rolcreatedb
                     AND NOT rolreplication AND NOT rolbypassrls) THEN
        RAISE EXCEPTION 'Provide a dedicated low-privilege listener login';
    END IF;
    EXECUTE format('LOCK TABLE public.%I IN SHARE ROW EXCLUSIVE MODE', rel);
    IF EXISTS (SELECT FROM pg_namespace WHERE nspname = 'sbi_readcache'
        AND (nspowner <> current_user::regrole OR obj_description(oid,'pg_namespace') IS DISTINCT FROM 'sbi-cache-v1'))
       OR EXISTS (SELECT FROM pg_event_trigger WHERE evtname = 'sbi_readcache_ddl'
        AND (evtowner <> current_user::regrole OR evtfoid IS DISTINCT FROM to_regprocedure('sbi_readcache.ddl_changed()')))
    THEN RAISE EXCEPTION 'Conflicting read cache objects'; END IF;
END
$pre$;

CREATE SCHEMA IF NOT EXISTS sbi_readcache;
COMMENT ON SCHEMA sbi_readcache IS 'sbi-cache-v1';
REVOKE ALL ON SCHEMA sbi_readcache FROM PUBLIC;
GRANT USAGE ON SCHEMA sbi_readcache TO :"listener";

-- One committed dirty marker per bucket, bounded even while listeners
-- are offline. The queue is logged and replicated with the business write.
-- Only the batch consumer takes the NOTIFY commit lock.
CREATE TABLE IF NOT EXISTS sbi_readcache.dirty (
    relation name NOT NULL,
    bucket integer NOT NULL CHECK (bucket BETWEEN 0 AND 65535),
    item bigint NOT NULL CHECK (item >= 0),
    queued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (relation, bucket)
) WITH (autovacuum_vacuum_threshold=256, autovacuum_vacuum_scale_factor=0.02);
REVOKE ALL ON sbi_readcache.dirty FROM PUBLIC;

-- Do not run row serialization as the installing superuser. Restrict
-- both SECURITY DEFINER functions to an internal, unloginable queue role.
DO $role$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname='sbi_cache_queue') THEN
        CREATE ROLE sbi_cache_queue NOLOGIN NOINHERIT;
        COMMENT ON ROLE sbi_cache_queue IS 'sbi-cache-queue-v1';
    ELSIF NOT EXISTS (
        SELECT FROM pg_roles WHERE rolname='sbi_cache_queue' AND NOT rolcanlogin
        AND NOT rolsuper AND NOT rolcreaterole AND NOT rolcreatedb AND NOT rolbypassrls
        AND NOT rolinherit AND NOT rolreplication
        AND shobj_description(oid,'pg_authid')='sbi-cache-queue-v1'
        AND NOT EXISTS (SELECT FROM pg_auth_members WHERE roleid=pg_roles.oid OR member=pg_roles.oid)
    ) THEN
        RAISE EXCEPTION 'Conflicting queue role';
    END IF;
END
$role$;
GRANT USAGE ON SCHEMA sbi_readcache TO sbi_cache_queue;
GRANT SELECT, INSERT, UPDATE, DELETE ON sbi_readcache.dirty TO sbi_cache_queue;

CREATE OR REPLACE FUNCTION sbi_readcache.changed() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $body$
DECLARE
    marker bigint := 0;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF OLD.id = NEW.id AND NEW.id > 0 AND
           (to_jsonb(OLD) - TG_ARGV[0]) = (to_jsonb(NEW) - TG_ARGV[0]) THEN
            marker := NEW.id;
        END IF;
    END IF;
    -- Do not use DO NOTHING: a concurrent drain may be deleting this key.
    -- Wait for that transaction, then reinsert the marker if it committed.
    INSERT INTO sbi_readcache.dirty AS d (relation, bucket, item)
    VALUES (TG_TABLE_NAME, (marker % 65536)::integer, marker)
    ON CONFLICT (relation, bucket) DO UPDATE
      SET item = CASE WHEN d.item = excluded.item THEN d.item ELSE 0 END;
    RETURN NULL;
END
$body$;
ALTER FUNCTION sbi_readcache.changed() OWNER TO sbi_cache_queue;

-- DELETE and broadcast commit atomically. SKIP LOCKED lets different
-- listeners cooperate without waiting for open business transactions.
CREATE OR REPLACE FUNCTION sbi_readcache.flush(rel text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $body$
DECLARE
    items bigint[];
    oldest timestamptz;
    healthy boolean;
BEGIN
    IF pg_is_in_recovery() OR current_setting('transaction_read_only')::boolean
       OR rel !~ '^[a-z_][a-z0-9_]{0,62}$' THEN RETURN false; END IF;
    WITH take AS MATERIALIZED (
      SELECT bucket FROM sbi_readcache.dirty WHERE relation=rel::name
      LIMIT 2048 FOR UPDATE SKIP LOCKED
    ), removed AS (
      DELETE FROM sbi_readcache.dirty d USING take
      WHERE d.relation=rel::name AND d.bucket=take.bucket
      RETURNING d.item, d.queued_at
    )
    SELECT array_agg(item), min(queued_at) INTO items, oldest FROM removed;
    IF items IS NULL THEN RETURN true; END IF;
    healthy := cardinality(items) < 2048 AND oldest > clock_timestamp() - interval '1 second';
    IF NOT healthy THEN
        PERFORM pg_notify('sbi_cache_ddl','');
    ELSE
        -- 256 x (19 decimal digits + separator) fits the NOTIFY payload.
        PERFORM pg_notify('sbi_cache_' || md5(rel),
            CASE WHEN cardinality(items) > 256 OR 0=ANY(items)
                 THEN '' ELSE array_to_string(items, ',') END);
    END IF;
    RETURN healthy;
END
$body$;
ALTER FUNCTION sbi_readcache.flush(text) OWNER TO sbi_cache_queue;
REVOKE ALL ON FUNCTION sbi_readcache.flush(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sbi_readcache.flush(text) TO :"listener";

-- A schema or privilege change suspends serving until a fresh connection
-- verifies the table and trigger contract. Never publish DDL text or rows.
CREATE OR REPLACE FUNCTION sbi_readcache.ddl_changed() RETURNS event_trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $body$
BEGIN
    PERFORM pg_notify('sbi_cache_ddl', '');
END
$body$;
REVOKE ALL ON FUNCTION sbi_readcache.changed(), sbi_readcache.ddl_changed() FROM PUBLIC;
DROP EVENT TRIGGER IF EXISTS sbi_readcache_ddl;
CREATE EVENT TRIGGER sbi_readcache_ddl ON ddl_command_end
    EXECUTE FUNCTION sbi_readcache.ddl_changed();

DO $install$
DECLARE
    rel text := current_setting('sbi.cache_relation');
    col text := current_setting('sbi.cache_mutable');
    tbl oid := to_regclass(format('public.%I',rel));
BEGIN
    IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid = tbl AND attnum > 0
                   AND NOT attisdropped AND attname = col)
       OR EXISTS (SELECT FROM pg_trigger WHERE tgrelid = tbl
                  AND tgname IN ('sbi_cache_update','sbi_cache_reset')
                  AND tgfoid <> 'sbi_readcache.changed()'::regprocedure)
    THEN RAISE EXCEPTION 'Missing mutable column or conflicting triggers'; END IF;
    EXECUTE format('CREATE OR REPLACE TRIGGER sbi_cache_update AFTER UPDATE ON public.%I
                    FOR EACH ROW EXECUTE FUNCTION sbi_readcache.changed(%L)', rel, col);
    EXECUTE format('CREATE OR REPLACE TRIGGER sbi_cache_reset AFTER INSERT OR DELETE OR TRUNCATE ON public.%I
                    FOR EACH STATEMENT EXECUTE FUNCTION sbi_readcache.changed()', rel);
END
$install$;

-- Recheck these conditions from the watcher at start, after reconnect and
-- on every heartbeat. The watcher also needs EXECUTE on flush(text).
CREATE OR REPLACE FUNCTION sbi_readcache.eligible(rel text) RETURNS boolean
LANGUAGE sql STABLE SET search_path = pg_catalog AS $body$
 SELECT NOT pg_is_in_recovery() AND NOT current_setting('transaction_read_only')::boolean
    AND EXISTS (
      SELECT FROM pg_class c
      JOIN pg_namespace n ON n.oid = c.relnamespace
      JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'id'
      JOIN pg_constraint k ON k.conrelid = c.oid AND k.contype = 'p' AND k.conkey = ARRAY[a.attnum]
      WHERE n.nspname = 'public' AND c.relname = rel AND c.relkind = 'r'
        AND NOT c.relrowsecurity AND NOT c.relforcerowsecurity AND NOT c.relhassubclass
        AND a.atttypid IN ('int2'::regtype,'int4'::regtype,'int8'::regtype)
        AND has_schema_privilege('authenticated',n.oid,'USAGE')
        AND has_table_privilege('authenticated',c.oid,'SELECT')
        AND EXISTS (SELECT FROM pg_trigger t JOIN pg_attribute m ON m.attrelid=c.oid
                    WHERE t.tgrelid=c.oid AND t.tgname='sbi_cache_update'
                      AND t.tgfoid='sbi_readcache.changed()'::regprocedure
                      AND t.tgenabled IN ('O','A') AND t.tgtype=17 AND t.tgqual IS NULL
                      AND t.tgattr=''::int2vector AND t.tgnargs=1
                      AND m.attnum>0 AND NOT m.attisdropped AND m.attname NOT IN ('id','category')
                      AND t.tgargs = convert_to(m.attname::text,current_setting('server_encoding')) || decode('00','hex'))
        AND EXISTS (SELECT FROM pg_trigger t WHERE t.tgrelid=c.oid AND t.tgname='sbi_cache_reset'
                      AND t.tgfoid='sbi_readcache.changed()'::regprocedure
                      AND t.tgenabled IN ('O','A') AND t.tgtype=44 AND t.tgqual IS NULL)
        AND EXISTS (SELECT FROM pg_event_trigger WHERE evtname='sbi_readcache_ddl'
                      AND evtenabled IN ('O','A') AND evtevent='ddl_command_end'
                      AND evtfoid='sbi_readcache.ddl_changed()'::regprocedure AND evttags IS NULL)
    )
$body$;
REVOKE ALL ON FUNCTION sbi_readcache.eligible(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sbi_readcache.eligible(text) TO :"listener";
DO $check$
BEGIN
    IF sbi_readcache.eligible(current_setting('sbi.cache_relation')) IS NOT TRUE THEN
        RAISE EXCEPTION 'Expected a non-RLS authenticated-readable table with a single integer id primary key';
    END IF;
END
$check$;
NOTIFY sbi_cache_ddl;
COMMIT;

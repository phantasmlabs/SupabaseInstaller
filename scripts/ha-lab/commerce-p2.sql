-- Disposable sbi_products / sbi_orders fixture ONLY. Run after cache-watch.sql.
-- psql -v sbi_commerce_lab=on -v listener=sbi_cache_watcher -f commerce-p2.sql
-- Stop P2 seats and rerun with -v uninstall=on to restore P1 triggers and RPC.
\set ON_ERROR_STOP on
\if :{?sbi_commerce_lab}
\else
\set sbi_commerce_lab off
\endif
\if :{?listener}
\else
\set listener sbi_cache_watcher
\endif
-- Opt in only on a nonpartitioned P6 fixture. Reapply without this
-- option before installing the partition experiment.
\if :{?p6_bulk}
\else
\set p6_bulk off
\endif
\if :{?p6_stock}
\else
\set p6_stock off
\endif
\if :{?uninstall}
\else
\set uninstall off
\endif
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '15s';
SET LOCAL sbi.commerce_lab = :'sbi_commerce_lab';
SET LOCAL sbi.listener = :'listener';
DO $guard$
BEGIN
    IF current_setting('sbi.commerce_lab') <> 'on' OR pg_is_in_recovery()
       OR current_database() <> 'postgres' OR current_user <> 'supabase_admin'
       OR NOT EXISTS (SELECT FROM pg_namespace WHERE nspname='sbi_readcache'
           AND nspowner=current_user::regrole AND obj_description(oid,'pg_namespace')='sbi-cache-v1')
       OR NOT EXISTS (SELECT FROM pg_proc WHERE oid='public.sbi_buy(integer,uuid)'::regprocedure
           AND proowner=current_user::regrole AND prosecdef AND prorettype='uuid'::regtype)
    THEN RAISE EXCEPTION 'Requires explicit opt-in on the commerce fixture writer with cache-watch.sql'; END IF;
    LOCK TABLE public.sbi_products, public.sbi_orders IN SHARE ROW EXCLUSIVE MODE;
END
$guard$;
DROP TRIGGER IF EXISTS sbi_p6_insert ON public.sbi_orders;
-- The queue lock also serializes migration with the collector. Never mix
-- old value-bearing events and new ID-only events across a mode change.
SET LOCAL sbi.stock_mode = :'p6_stock';
DO $switch$
DECLARE inventory regclass := to_regclass('sbi_readcache.p6_inventory');
BEGIN
    IF inventory IS NOT NULL AND NOT EXISTS (
        SELECT FROM pg_class WHERE oid=inventory AND relkind='v' AND relowner=current_user::regrole
            AND obj_description(oid,'pg_class')='sbi-p6-stock-v1'
    ) THEN RAISE EXCEPTION 'Unmanaged inventory projection'; END IF;
    IF (inventory IS NOT NULL OR current_setting('sbi.stock_mode')::boolean) AND to_regclass('sbi_readcache.pending') IS NOT NULL THEN
        LOCK TABLE sbi_readcache.pending IN SHARE ROW EXCLUSIVE MODE;
        IF EXISTS (SELECT FROM sbi_readcache.pending WHERE bucket > 0) THEN
            DELETE FROM sbi_readcache.pending WHERE bucket > 0;
            INSERT INTO sbi_readcache.pending(bucket,marker) VALUES (1048577,'p');
        END IF;
    END IF;
END
$switch$;
DROP VIEW IF EXISTS sbi_readcache.p6_inventory;
\if :uninstall
DROP TRIGGER IF EXISTS sbi_p2_orders ON public.sbi_orders;
DROP TRIGGER IF EXISTS sbi_p2_clear ON public.sbi_orders;
CREATE OR REPLACE TRIGGER sbi_cache_update AFTER UPDATE ON public.sbi_products
    FOR EACH ROW EXECUTE FUNCTION sbi_readcache.changed('stock');
CREATE OR REPLACE TRIGGER sbi_cache_reset AFTER INSERT OR DELETE OR TRUNCATE ON public.sbi_products
    FOR EACH STATEMENT EXECUTE FUNCTION sbi_readcache.changed();
DROP FUNCTION IF EXISTS sbi_readcache.commerce_eligible(), sbi_readcache.collect(bigint), sbi_readcache.commerce_changed();
DROP TABLE IF EXISTS sbi_readcache.pending, sbi_readcache.batches;
CREATE OR REPLACE FUNCTION public.sbi_buy(sku int,oid uuid) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE buyer uuid := auth.uid(); cost int;
BEGIN
 IF buyer IS NULL THEN RAISE EXCEPTION 'unauthorized'; END IF;
 UPDATE public.sbi_products SET stock=stock-1 WHERE id=sku AND stock>0 RETURNING price INTO STRICT cost;
 INSERT INTO public.sbi_orders(id,customer,product,amount) VALUES (oid,buyer,sku,cost);
 RETURN oid;
END $$;
\else
DO $guard$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname=current_setting('sbi.listener')
          AND rolcanlogin AND NOT rolsuper AND NOT rolcreaterole AND NOT rolcreatedb
          AND NOT rolreplication AND NOT rolbypassrls)
       OR NOT has_schema_privilege(current_setting('sbi.listener'),'sbi_readcache','USAGE')
       OR NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='public.sbi_orders'::regclass
          AND attname='customer' AND atttypid='uuid'::regtype AND attnotnull)
       OR NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='public.sbi_products'::regclass
          AND attname='stock' AND atttypid='int4'::regtype AND attnotnull)
    THEN RAISE EXCEPTION 'Invalid lab listener or fixture'; END IF;
END
$guard$;

-- Switching the invalidation mode on an existing batch installation
-- must not replace its idempotent public RPC.
SELECT to_regprocedure('sbi_readcache.buy_batch(text[],integer[],text[])') IS NOT NULL AS keep_batch_rpc \gset
\if :keep_batch_rpc
DO $batch$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_proc WHERE oid='sbi_readcache.buy_batch(text[],integer[],text[])'::regprocedure
                   AND proowner=current_user::regrole AND obj_description(oid,'pg_proc')='sbi-lab-batch-v1')
    THEN RAISE EXCEPTION 'Unexpected batch RPC'; END IF;
END
$batch$;
\else
-- One execution plan, one auth check, same guarded stock decrement and
-- exact price. No row still raises NO_DATA_FOUND. Duplicate IDs roll back
-- the entire statement. CREATE OR REPLACE retains the RPC owner and ACL.
CREATE OR REPLACE FUNCTION public.sbi_buy(sku int,oid uuid) RETURNS uuid
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE buyer uuid := auth.uid(); purchased uuid;
BEGIN
    IF buyer IS NULL THEN RAISE EXCEPTION 'unauthorized'; END IF;
    WITH sold AS (
        UPDATE public.sbi_products SET stock=stock-1 WHERE id=sku AND stock>0 RETURNING price
    )
    INSERT INTO public.sbi_orders(id,customer,product,amount)
        SELECT oid,buyer,sku,price FROM sold RETURNING id INTO STRICT purchased;
    RETURN purchased;
END $$;
\endif

-- Bounded, logged queue. A bucket collision promotes the marker to a full
-- reset, never to the other customer's or product's value. SKIP LOCKED
-- drains cannot pass an earlier update for the same bucket.
CREATE TABLE IF NOT EXISTS sbi_readcache.pending (
    bucket integer PRIMARY KEY CHECK (bucket BETWEEN -1048577 AND 1048577),
    marker text NOT NULL,
    queued_at timestamptz NOT NULL DEFAULT clock_timestamp()
) WITH (autovacuum_vacuum_threshold=256, autovacuum_vacuum_scale_factor=0.02);
CREATE TABLE IF NOT EXISTS sbi_readcache.batches (
    slot integer PRIMARY KEY CHECK (slot BETWEEN 0 AND 127),
    seq bigint NOT NULL, payload text NOT NULL
);
REVOKE ALL ON sbi_readcache.pending, sbi_readcache.batches FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON sbi_readcache.pending, sbi_readcache.batches TO sbi_cache_queue;

CREATE OR REPLACE FUNCTION sbi_readcache.commerce_changed() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE k int; m text; customer_id uuid;
BEGIN
    IF TG_TABLE_NAME='sbi_products' THEN
        k := 1048577; m := 'p';
        IF TG_OP='UPDATE' AND TG_LEVEL='STATEMENT' THEN
            -- One bounded event for an entire sale. Capture IDs only.
            -- Never publish a stale value from a delayed drain.
            SELECT CASE WHEN count(*)>256 OR bool_or(
                     n.id IS NULL OR o.id IS NULL OR n.id<=0 OR n.stock<0 OR
                     (n.category,n.name,n.price,n.description) IS DISTINCT FROM
                     (o.category,o.name,o.price,o.description))
                   THEN 'p' ELSE string_agg('s'||n.id::text,',') END
              INTO m FROM (SELECT * FROM sbi_after LIMIT 257) n
              FULL JOIN (SELECT * FROM sbi_before LIMIT 257) o USING (id);
            IF m IS NULL THEN RETURN NULL; END IF;
            IF m<>'p' THEN k := 1 + (pg_current_xact_id()::text::bigint & 1048575); END IF;
        ELSIF TG_OP='UPDATE' THEN
            -- Compare typed fields directly instead of serializing every
            -- description and column name to JSON twice per purchase.
            OLD.stock := NEW.stock;
            IF NEW.id>0 AND NEW.stock>=0 AND OLD IS NOT DISTINCT FROM NEW THEN
                k := 1 + NEW.id % 1048576;
                m := NEW.id::text || ':' || NEW.stock::text;
            END IF;
        END IF;
    ELSIF TG_OP='INSERT' AND TG_LEVEL='STATEMENT' THEN
        -- Orders invalidate a session, never assign a value. Different
        -- transactions for one buyer need not contend for the same key.
        -- Bound both input work and payload even on a bulk import.
        SELECT CASE WHEN count(*)>256 THEN 'o' ELSE string_agg(DISTINCT customer::text,',') END
          INTO m FROM (SELECT customer FROM sbi_inserted LIMIT 257) r;
        IF m IS NULL THEN RETURN NULL; END IF;
        k := -1 - (pg_current_xact_id()::text::bigint & 1048575);
    ELSE
        IF TG_OP='INSERT' THEN customer_id:=NEW.customer;
        ELSIF TG_OP='DELETE' THEN customer_id:=OLD.customer;
        ELSIF TG_OP='UPDATE' AND NEW.customer=OLD.customer THEN customer_id:=NEW.customer;
        END IF;
        IF customer_id IS NULL THEN
            k := -1048577; m := 'o';
        ELSE
            k := -1 - (hashtext(customer_id::text) & 1048575);
            m := customer_id::text;
        END IF;
    END IF;
    INSERT INTO sbi_readcache.pending AS d (bucket,marker) VALUES (k,m)
    ON CONFLICT (bucket) DO UPDATE SET marker =
       CASE WHEN split_part(d.marker,':',1)=split_part(excluded.marker,':',1) THEN excluded.marker
            WHEN excluded.bucket>0 THEN 'p' ELSE 'o' END;
    RETURN NULL;
END $$;
ALTER FUNCTION sbi_readcache.commerce_changed() OWNER TO sbi_cache_queue;
REVOKE ALL ON FUNCTION sbi_readcache.commerce_changed() FROM PUBLIC;
\if :p6_stock
-- Restrict the existing NOLOGIN collector to a two-column projection.
CREATE VIEW sbi_readcache.p6_inventory AS SELECT id,stock FROM public.sbi_products;
COMMENT ON VIEW sbi_readcache.p6_inventory IS 'sbi-p6-stock-v1';
REVOKE ALL ON sbi_readcache.p6_inventory FROM PUBLIC;
GRANT SELECT ON sbi_readcache.p6_inventory TO sbi_cache_queue;
CREATE OR REPLACE TRIGGER sbi_cache_update AFTER UPDATE ON public.sbi_products
    REFERENCING OLD TABLE AS sbi_before NEW TABLE AS sbi_after
    FOR EACH STATEMENT EXECUTE FUNCTION sbi_readcache.commerce_changed();
\else
CREATE OR REPLACE TRIGGER sbi_cache_update AFTER UPDATE ON public.sbi_products
    FOR EACH ROW EXECUTE FUNCTION sbi_readcache.commerce_changed();
\endif
CREATE OR REPLACE TRIGGER sbi_cache_reset AFTER INSERT OR DELETE OR TRUNCATE ON public.sbi_products
    FOR EACH STATEMENT EXECUTE FUNCTION sbi_readcache.commerce_changed();
\if :p6_bulk
DO $bulk$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_class WHERE oid='public.sbi_orders'::regclass
                   AND relkind='r' AND NOT relhassubclass) THEN
        RAISE EXCEPTION 'P6 batch invalidation needs a nonpartitioned fixture';
    END IF;
END
$bulk$;
CREATE OR REPLACE TRIGGER sbi_p2_orders AFTER UPDATE OR DELETE ON public.sbi_orders
    FOR EACH ROW EXECUTE FUNCTION sbi_readcache.commerce_changed();
CREATE TRIGGER sbi_p6_insert AFTER INSERT ON public.sbi_orders
    REFERENCING NEW TABLE AS sbi_inserted
    FOR EACH STATEMENT EXECUTE FUNCTION sbi_readcache.commerce_changed();
\else
CREATE OR REPLACE TRIGGER sbi_p2_orders AFTER INSERT OR UPDATE OR DELETE ON public.sbi_orders
    FOR EACH ROW EXECUTE FUNCTION sbi_readcache.commerce_changed();
\endif
CREATE OR REPLACE TRIGGER sbi_p2_clear AFTER TRUNCATE ON public.sbi_orders
    FOR EACH STATEMENT EXECUTE FUNCTION sbi_readcache.commerce_changed();

-- NOTIFY is unauthenticated and visible to other DB users. Never put stock
-- values or customer identifiers there. Each watcher independently reads
-- the same protected ring, in drain commit order. A gap fences all entries.
CREATE OR REPLACE FUNCTION sbi_readcache.collect(prev bigint) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE payload_out text; n bigint; oldest timestamptz; total int; history text;
BEGIN
    IF pg_is_in_recovery() OR current_setting('transaction_read_only')::boolean OR prev IS NULL THEN RETURN ''; END IF;
    IF pg_try_advisory_xact_lock(1524136085, 2346743) THEN
        WITH take AS MATERIALIZED (
            SELECT bucket FROM sbi_readcache.pending LIMIT 2048 FOR UPDATE SKIP LOCKED
        ), removed AS (
            DELETE FROM sbi_readcache.pending d USING take WHERE d.bucket=take.bucket
            RETURNING d.marker,d.queued_at
        )
        SELECT string_agg(marker,','), min(queued_at), count(*) INTO payload_out, oldest, total FROM removed;
        IF total>0 THEN
            SELECT coalesce(max(seq),0)+1 INTO n FROM sbi_readcache.batches;
            IF total=2048 OR length(payload_out)-length(replace(payload_out,',',''))>=2047 OR oldest < clock_timestamp()-interval '1 second' THEN payload_out:='!'; END IF;
            IF strpos(payload_out,'s')>0 THEN
                -- Collectors are serialized. Re-read all touched IDs in one
                -- snapshot, including any IDs skipped by an earlier collector.
                WITH events AS MATERIALIZED (
                    SELECT DISTINCT v, CASE WHEN left(v,1)='s' THEN substr(v,2)::integer END AS id
                    FROM unnest(string_to_array(payload_out,',')) v
                )
                SELECT string_agg(CASE WHEN e.id IS NULL THEN e.v
                                       WHEN i.stock IS NULL OR i.stock<0 THEN 'p'
                                       ELSE e.id::text||':'||i.stock::text END,',')
                  INTO payload_out FROM events e LEFT JOIN sbi_readcache.p6_inventory i ON i.id=e.id;
            END IF;
            INSERT INTO sbi_readcache.batches(slot,seq,payload) VALUES (n%128,n,payload_out)
            ON CONFLICT(slot) DO UPDATE SET seq=excluded.seq,payload=excluded.payload;
            IF payload_out='!' THEN RETURN ''; END IF;
        END IF;
    END IF;
    SELECT coalesce(max(seq),0),count(*) FILTER (WHERE seq>prev),
           string_agg(payload,';' ORDER BY seq) FILTER (WHERE seq>prev AND prev>=0)
    INTO n,total,history FROM sbi_readcache.batches;
    IF prev<0 THEN RETURN n::text || '|'; END IF;
    IF n-prev<>total THEN RETURN ''; END IF;
    RETURN n::text || '|' || coalesce(history,'');
END $$;
ALTER FUNCTION sbi_readcache.collect(bigint) OWNER TO sbi_cache_queue;
REVOKE ALL ON FUNCTION sbi_readcache.collect(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sbi_readcache.collect(bigint) TO :"listener";

CREATE OR REPLACE FUNCTION sbi_readcache.commerce_eligible() RETURNS boolean
LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT NOT pg_is_in_recovery() AND NOT current_setting('transaction_read_only')::boolean
    AND has_schema_privilege('authenticated','public','USAGE')
    AND has_table_privilege('authenticated','public.sbi_products','SELECT')
    AND has_table_privilege('authenticated','public.sbi_orders','SELECT')
    AND EXISTS (SELECT FROM pg_class WHERE oid='public.sbi_products'::regclass
        AND relkind='r' AND NOT relrowsecurity AND NOT relforcerowsecurity AND NOT relhassubclass)
    AND EXISTS (SELECT FROM pg_constraint k JOIN pg_attribute a ON a.attrelid=k.conrelid
        WHERE k.conrelid='public.sbi_products'::regclass AND k.contype='p' AND a.attname='id'
        AND a.atttypid='int4'::regtype AND k.conkey=ARRAY[a.attnum])
    AND EXISTS (SELECT FROM pg_class c WHERE c.oid='public.sbi_orders'::regclass
        AND c.relrowsecurity AND ((c.relkind='r' AND NOT c.relhassubclass) OR (
            c.relkind='p' AND obj_description(c.oid,'pg_class')='sbi-lab-order-hash-v1'
            AND pg_get_partkeydef(c.oid)='HASH (customer)'
            AND 16=(SELECT count(*) FROM pg_inherits WHERE inhparent=c.oid)
            AND 16=(SELECT count(*) FROM pg_inherits i
                JOIN pg_class leaf ON leaf.oid=i.inhrelid
                JOIN pg_namespace ns ON ns.oid=leaf.relnamespace
                WHERE i.inhparent=c.oid AND NOT i.inhdetachpending
                AND ns.nspname='sbi_lab_partitions' AND leaf.relowner=c.relowner
                AND leaf.relkind='r' AND leaf.relrowsecurity
                AND NOT has_schema_privilege('authenticated',ns.oid,'USAGE')
                AND NOT EXISTS (
                    SELECT FROM (VALUES ('sbi_p2_orders',29),('sbi_order_id',29),
                                ('sbi_order_leaf_clear',32)) v(trig,kind)
                    WHERE NOT EXISTS (SELECT FROM pg_trigger t JOIN pg_proc f ON f.oid=t.tgfoid
                        WHERE t.tgrelid=leaf.oid AND t.tgname=v.trig AND t.tgtype=v.kind
                        AND t.tgenabled IN ('O','A') AND t.tgqual IS NULL AND t.tgnargs=0
                        AND t.tgattr=''::int2vector AND
                            CASE WHEN v.trig='sbi_p2_orders'
                                THEN t.tgfoid='sbi_readcache.commerce_changed()'::regprocedure
                                ELSE f.pronamespace=ns.oid AND f.proname='maintain_ids' AND f.proowner=c.relowner
                            END))
            )
        )))
    AND EXISTS (SELECT FROM pg_event_trigger WHERE evtname='sbi_readcache_ddl'
        AND evtenabled IN ('O','A') AND evtevent='ddl_command_end'
        AND evtfoid='sbi_readcache.ddl_changed()'::regprocedure AND evttags IS NULL)
    AND NOT EXISTS (
        SELECT FROM (VALUES ('public.sbi_products'::regclass,'sbi_cache_update',17),
            ('public.sbi_products'::regclass,'sbi_cache_reset',44),
            ('public.sbi_orders'::regclass,'sbi_p2_orders',29),
            ('public.sbi_orders'::regclass,'sbi_p2_clear',32)) v(tbl,trig,kind)
        WHERE NOT EXISTS (SELECT FROM pg_trigger t WHERE t.tgrelid=v.tbl AND t.tgname=v.trig
            AND (t.tgtype=v.kind OR (
                v.trig='sbi_cache_update' AND t.tgtype=16 AND t.tgoldtable='sbi_before'
                AND t.tgnewtable='sbi_after'
                AND obj_description(to_regclass('sbi_readcache.p6_inventory'),'pg_class')='sbi-p6-stock-v1'
                AND (SELECT array_agg(attname::text ORDER BY attname) FROM pg_attribute
                     WHERE attrelid=v.tbl AND attnum>0 AND NOT attisdropped)
                     = ARRAY['category','description','id','name','price','stock']
            ) OR (
                v.trig='sbi_p2_orders' AND t.tgtype=25
                AND EXISTS (SELECT FROM pg_class o WHERE o.oid=t.tgrelid AND o.relkind='r' AND NOT o.relhassubclass)
                AND EXISTS (SELECT FROM pg_trigger i WHERE i.tgrelid=t.tgrelid
                    AND i.tgname='sbi_p6_insert' AND i.tgtype=4 AND i.tgnewtable='sbi_inserted'
                    AND i.tgenabled IN ('O','A') AND i.tgqual IS NULL AND i.tgnargs=0
                    AND i.tgattr=''::int2vector AND i.tgfoid=t.tgfoid)))
            AND t.tgenabled IN ('O','A') AND t.tgqual IS NULL
            AND t.tgattr=''::int2vector AND t.tgnargs=0
            AND t.tgfoid='sbi_readcache.commerce_changed()'::regprocedure))
$$;
REVOKE ALL ON FUNCTION sbi_readcache.commerce_eligible() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sbi_readcache.commerce_eligible() TO :"listener";
DO $verify$
BEGIN
    IF sbi_readcache.commerce_eligible() IS NOT TRUE THEN RAISE EXCEPTION 'Invalid P2 trigger or table contract'; END IF;
END
$verify$;
\endif
NOTIFY sbi_cache_ddl;
COMMIT;

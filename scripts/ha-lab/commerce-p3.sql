-- Disposable P2 commerce fixture only. Run as supabase_admin after commerce-p2.sql.
-- Before installing, create a dedicated LOGIN NOINHERIT sbi_batch_writer.
-- Never grant this identity to a user of the public REST API. Only the trusted
-- gateway that validates the customers' JWTs may submit a batch.
-- Install with -v sbi_commerce_lab=on. Drain P3 and add -v uninstall=on to revert.
\set ON_ERROR_STOP on
\if :{?sbi_commerce_lab}
\else
\set sbi_commerce_lab off
\endif
\if :{?buyer}
\else
\set buyer sbi_batch_writer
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
SET LOCAL sbi.buyer = :'buyer';
DO $guard$
DECLARE batch_oid oid := to_regprocedure('sbi_readcache.buy_batch(text[],integer[],text[])');
BEGIN
    IF current_setting('sbi.commerce_lab') <> 'on' OR pg_is_in_recovery()
       OR current_database() <> 'postgres' OR current_user <> 'supabase_admin'
       OR current_setting('sbi.buyer') <> 'sbi_batch_writer'
       OR NOT EXISTS (SELECT FROM pg_namespace WHERE nspname='sbi_readcache'
           AND nspowner=current_user::regrole AND obj_description(oid,'pg_namespace')='sbi-cache-v1')
       OR NOT EXISTS (SELECT FROM pg_proc WHERE oid='public.sbi_buy(integer,uuid)'::regprocedure
           AND proowner=current_user::regrole AND prosecdef AND prorettype='uuid'::regtype)
       OR (batch_oid IS NOT NULL AND NOT EXISTS (SELECT FROM pg_proc WHERE oid=batch_oid
           AND proowner=current_user::regrole AND obj_description(oid,'pg_proc')='sbi-lab-batch-v1'))
    THEN RAISE EXCEPTION 'Expected the P2 lab fixture on the primary'; END IF;
    LOCK TABLE public.sbi_products, public.sbi_orders IN SHARE ROW EXCLUSIVE MODE;
END
$guard$;
\if :uninstall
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
DROP FUNCTION IF EXISTS sbi_readcache.buy_batch(text[],integer[],text[]);
REVOKE USAGE ON SCHEMA sbi_readcache FROM sbi_batch_writer;
\else
DO $roles$
BEGIN
    IF sbi_readcache.commerce_eligible() IS NOT TRUE OR NOT EXISTS (
        SELECT FROM pg_roles r WHERE rolname='sbi_batch_writer' AND rolcanlogin AND NOT rolinherit
        AND NOT rolsuper AND NOT rolcreaterole AND NOT rolcreatedb AND NOT rolreplication
        AND NOT rolbypassrls AND NOT EXISTS (SELECT FROM pg_auth_members a
                                           WHERE a.roleid=r.oid OR a.member=r.oid)
        AND NOT has_schema_privilege(r.oid,'sbi_readcache','CREATE')
        AND NOT has_table_privilege(r.oid,'public.sbi_orders','SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
        AND NOT has_table_privilege(r.oid,'public.sbi_products','SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
    ) THEN RAISE EXCEPTION 'Require P2 and a dedicated sbi_batch_writer LOGIN NOINHERIT'; END IF;
END
$roles$;
GRANT USAGE ON SCHEMA sbi_readcache TO sbi_batch_writer;

-- Both entry points use the same transaction locks. Hash collisions merely
-- serialize unrelated order IDs. The order PK remains the final uniqueness
-- constraint. Lock before taking the statement snapshot for replay checks.
CREATE OR REPLACE FUNCTION sbi_readcache.buy_batch(customers text[], skus integer[], order_ids text[])
RETURNS TABLE(status text) LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path=pg_catalog AS $$
DECLARE
    buyers uuid[] := customers::uuid[];
    ids uuid[] := order_ids::uuid[];
BEGIN
    IF cardinality(ids) IS NULL OR cardinality(ids) NOT BETWEEN 1 AND 256
       OR cardinality(buyers) IS DISTINCT FROM cardinality(ids)
       OR cardinality(skus) IS DISTINCT FROM cardinality(ids)
       OR array_ndims(ids) <> 1 OR array_ndims(buyers) <> 1 OR array_ndims(skus) <> 1
       OR array_position(ids,NULL) IS NOT NULL OR array_position(buyers,NULL) IS NOT NULL
       OR array_position(skus,NULL) IS NOT NULL THEN
        RAISE EXCEPTION 'Invalid purchase batch' USING ERRCODE='22023';
    END IF;
    PERFORM pg_advisory_xact_lock(1524136086,k)
    FROM (SELECT DISTINCT uuid_hash(x) AS k FROM unnest(ids) AS i(x) ORDER BY 1) AS keys;

    RETURN QUERY
    WITH requests AS MATERIALIZED (
        SELECT * FROM unnest(buyers,skus,ids) WITH ORDINALITY AS r(customer,sku,oid,pos)
    ), firsts AS MATERIALIZED (
        SELECT DISTINCT ON (r.oid) r.* FROM requests r ORDER BY r.oid,r.pos
    ), existing AS MATERIALIZED (
        SELECT o.id,o.customer,o.product
        FROM firsts f JOIN public.sbi_orders o ON o.id=f.oid
    ), fresh AS MATERIALIZED (
        SELECT f.* FROM firsts f WHERE NOT EXISTS (SELECT FROM existing e WHERE e.id=f.oid)
    ), locked AS MATERIALIZED (
        SELECT p.id,p.stock FROM public.sbi_products p
        WHERE p.id IN (SELECT f.sku FROM fresh f)
        ORDER BY p.id FOR NO KEY UPDATE OF p
    ), ranked AS (
        SELECT f.*,l.stock,row_number() OVER (PARTITION BY f.sku ORDER BY f.pos) AS priority
        FROM fresh f JOIN locked l ON l.id=f.sku
    ), accepted AS MATERIALIZED (
        SELECT * FROM ranked WHERE priority<=stock
    ), sold AS (
        UPDATE public.sbi_products p SET stock=p.stock-q.qty
        FROM (SELECT sku,count(*)::integer AS qty FROM accepted GROUP BY sku) q
        WHERE p.id=q.sku AND p.stock>=q.qty RETURNING p.id,p.price
    ), inserted AS (
        INSERT INTO public.sbi_orders(id,customer,product,amount)
        SELECT a.oid,a.customer,a.sku,s.price FROM accepted a JOIN sold s ON s.id=a.sku
        -- Use the same order as the P2 trigger's customer buckets. This
        -- prevents two batches locking the same dirty markers in reverse.
        ORDER BY (hashtext(a.customer::text) & 1048575),a.pos
        RETURNING id,customer,product
    ), purchases AS (
        SELECT * FROM existing UNION ALL SELECT * FROM inserted
    )
    SELECT CASE WHEN p.id IS NULL THEN 'unavailable'
                WHEN p.customer=r.customer AND p.product=r.sku THEN 'ok'
                ELSE 'conflict' END
    FROM requests r LEFT JOIN purchases p ON p.id=r.oid ORDER BY r.pos;
END $$;
COMMENT ON FUNCTION sbi_readcache.buy_batch(text[],integer[],text[]) IS 'sbi-lab-batch-v1';
REVOKE ALL ON FUNCTION sbi_readcache.buy_batch(text[],integer[],text[]) FROM PUBLIC, anon, authenticated, service_role, authenticator;
GRANT EXECUTE ON FUNCTION sbi_readcache.buy_batch(text[],integer[],text[]) TO sbi_batch_writer;

-- Preserve public RPC shape, ACLs and owner. A replay by the same principal
-- for the same SKU succeeds without acquiring another stock unit.
CREATE OR REPLACE FUNCTION public.sbi_buy(sku int,oid uuid) RETURNS uuid
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE buyer uuid := auth.uid(); outcome text;
BEGIN
    IF buyer IS NULL THEN RAISE EXCEPTION 'unauthorized'; END IF;
    SELECT b.status INTO STRICT outcome
    FROM sbi_readcache.buy_batch(ARRAY[buyer::text],ARRAY[sku],ARRAY[oid::text]) AS b;
    IF outcome='conflict' THEN RAISE unique_violation USING MESSAGE='Order conflict'; END IF;
    IF outcome<>'ok' THEN RAISE no_data_found; END IF;
    RETURN oid;
END $$;
\endif
NOTIFY sbi_cache_ddl;
COMMIT;

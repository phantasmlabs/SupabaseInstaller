-- Rollback-only exercises for the P6 lab, after commerce-p3.sql.
-- Requires -v sbi_commerce_lab=on -v shard=0 (or 1).
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '10s';
SET LOCAL sbi.commerce_lab = :'sbi_commerce_lab';
SET LOCAL sbi.shard = :'shard';
DO $test$
DECLARE
    part integer := current_setting('sbi.shard')::integer;
    sku integer := 42 + part;
    remote_sku integer := 43 - part;
    customer_id text := gen_random_uuid()::text;
    prefix text := left(gen_random_uuid()::text,35);
    local_id text := prefix || part;
    remote_id text := prefix || (1-part);
    before_stock integer;
    result text[];
    rejected_by text;
BEGIN
    IF current_setting('sbi.commerce_lab') <> 'on' OR part NOT IN (0,1)
       OR pg_is_in_recovery() OR current_database()<>'postgres' OR current_user<>'supabase_admin'
       OR sbi_readcache.commerce_eligible() IS NOT TRUE THEN
       RAISE EXCEPTION 'Expected an explicitly enabled P6 writer';
    END IF;
    SELECT stock INTO STRICT before_stock FROM public.sbi_products WHERE id=sku FOR UPDATE;
    BEGIN
        PERFORM * FROM sbi_readcache.buy_batch(ARRAY[customer_id],ARRAY[sku],ARRAY[remote_id]);
        RAISE EXCEPTION 'foreign order UUID accepted';
    EXCEPTION WHEN check_violation THEN
        GET STACKED DIAGNOSTICS rejected_by = CONSTRAINT_NAME;
        IF rejected_by IS DISTINCT FROM 'sbi_p6_order_owner' THEN RAISE; END IF;
    END;
    BEGIN
        INSERT INTO public.sbi_products VALUES(remote_sku,remote_sku,'misrouted',1,1,'');
        RAISE EXCEPTION 'foreign SKU accepted';
    EXCEPTION WHEN check_violation THEN
        GET STACKED DIAGNOSTICS rejected_by = CONSTRAINT_NAME;
        IF rejected_by IS DISTINCT FROM 'sbi_p6_product_owner' THEN RAISE; END IF;
    END;
    SELECT array_agg(status ORDER BY ord) INTO result
    FROM sbi_readcache.buy_batch(
        ARRAY[customer_id,customer_id,customer_id,customer_id],
        ARRAY[sku,sku,remote_sku,remote_sku],
        ARRAY[local_id,local_id,local_id,remote_id]
    ) WITH ORDINALITY AS b(status,ord);
    IF result IS DISTINCT FROM ARRAY['ok','ok','conflict','unavailable']
        OR (SELECT stock FROM public.sbi_products WHERE id=sku) IS DISTINCT FROM before_stock-1
        OR (SELECT count(*) FROM public.sbi_orders WHERE id IN (local_id::uuid,remote_id::uuid))<>1
    THEN RAISE EXCEPTION 'Broken shard isolation, idempotency or inventory: %',result; END IF;
END
$test$;
ROLLBACK;

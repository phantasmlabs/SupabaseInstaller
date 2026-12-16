-- Run on the idle, seeded partition fixture after P3. Check guards and
-- cross-leaf invariants, including direct privileged DML. All work rolls back.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path=pg_catalog;
SET LOCAL lock_timeout='2s';
SET LOCAL statement_timeout='15s';
DO $check$
DECLARE
    first_id uuid;
    first_leaf regclass;
    second_customer uuid;
    second_leaf regclass;
    fresh uuid := gen_random_uuid();
BEGIN
    IF current_user<>'supabase_admin' OR NOT sbi_readcache.commerce_eligible()
       OR obj_description('public.sbi_orders'::regclass,'pg_class') IS DISTINCT FROM 'sbi-lab-order-hash-v1'
       OR (SELECT count(*) FROM sbi_lab_partitions.ids)<>(SELECT count(*) FROM public.sbi_orders)
       OR has_schema_privilege('authenticated','sbi_lab_partitions','USAGE')
    THEN RAISE EXCEPTION 'Invalid partition fixture or permissions'; END IF;
    SELECT id,tableoid INTO STRICT first_id,first_leaf FROM public.sbi_orders LIMIT 1;
    SELECT customer,tableoid INTO STRICT second_customer,second_leaf FROM public.sbi_orders
        WHERE tableoid<>first_leaf LIMIT 1;
    BEGIN
        EXECUTE format('INSERT INTO %s (id,customer,product,amount) VALUES ($1,$2,42,1)',second_leaf)
            USING first_id,second_customer;
        RAISE EXCEPTION 'Cross-partition order ID collision accepted';
    EXCEPTION WHEN unique_violation THEN NULL;
    END;
    DELETE FROM sbi_readcache.pending;
    EXECUTE format('INSERT INTO %s (id,customer,product,amount) VALUES ($1,$2,42,1)',second_leaf)
        USING fresh,second_customer;
    IF NOT EXISTS (SELECT FROM sbi_readcache.pending WHERE marker=second_customer::text)
       OR NOT EXISTS (SELECT FROM sbi_lab_partitions.ids WHERE part=second_leaf AND id=fresh)
    THEN RAISE EXCEPTION 'Direct leaf insert missed the cache or the global key'; END IF;
    EXECUTE format('ALTER TABLE %s DISABLE TRIGGER sbi_p2_orders',second_leaf);
    IF sbi_readcache.commerce_eligible() THEN RAISE EXCEPTION 'Disabled leaf trigger undetected'; END IF;
    EXECUTE format('ALTER TABLE %s ENABLE TRIGGER sbi_p2_orders',second_leaf);
    EXECUTE format('TRUNCATE TABLE %s',second_leaf);
    IF EXISTS (SELECT FROM sbi_lab_partitions.ids WHERE part=second_leaf)
       OR NOT EXISTS (SELECT FROM sbi_lab_partitions.ids WHERE id=first_id)
    THEN RAISE EXCEPTION 'Leaf truncate touched the wrong IDs'; END IF;
    TRUNCATE public.sbi_orders;
    IF EXISTS (SELECT FROM sbi_lab_partitions.ids) OR NOT EXISTS (SELECT FROM sbi_readcache.pending WHERE marker='o')
    THEN RAISE EXCEPTION 'Parent truncate did not clear IDs and queue an order reset'; END IF;
END
$check$;
ROLLBACK;

BEGIN;
SET LOCAL request.jwt.claims='{"sub":"4332f2d5-2a81-5825-27bb-fb88e6c9b9d1"}';
SET LOCAL ROLE authenticated;
DO $rls$
BEGIN
    IF NOT EXISTS (SELECT FROM public.sbi_orders)
        OR EXISTS (SELECT FROM public.sbi_orders WHERE customer<>auth.uid())
    THEN RAISE EXCEPTION 'Unexpected owner visibility'; END IF;
END
$rls$;
ROLLBACK;

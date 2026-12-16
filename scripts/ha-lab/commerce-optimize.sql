-- Disposable commerce fixture only. Requires psql -v sbi_commerce_lab=on.
-- Reapply after each seed, before warming the cluster. CLUSTER rewrites the
-- table with an exclusive lock. Never run this as a tenant migration.
\set ON_ERROR_STOP on
\if :{?sbi_commerce_lab}
\else
\set sbi_commerce_lab off
\endif
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '30s';
SET LOCAL sbi.commerce_lab = :'sbi_commerce_lab';
DO $fixture$
BEGIN
  IF current_setting('sbi.commerce_lab') <> 'on' OR pg_is_in_recovery()
     OR current_database() <> 'postgres' OR current_user <> 'supabase_admin' THEN
    RAISE EXCEPTION 'Requires explicit fixture opt-in on the lab writer';
  END IF;
  LOCK TABLE public.sbi_products, public.sbi_orders IN ACCESS EXCLUSIVE MODE NOWAIT;
  IF (SELECT count(*) FROM public.sbi_products) <> 50000
     OR EXISTS (SELECT FROM public.sbi_products WHERE id NOT BETWEEN 1 AND 50000
       OR category <> id % 100 OR stock <> 100000 OR name <> 'SKU-' || id)
     OR (SELECT count(*) FROM public.sbi_orders) <> 100000
     OR NOT (SELECT relrowsecurity FROM pg_class WHERE oid = 'public.sbi_orders'::regclass)
     OR to_regprocedure('public.sbi_buy(integer,uuid)') IS NULL THEN
    RAISE EXCEPTION 'Only the freshly seeded commerce fixture is supported';
  END IF;
END
$fixture$;
-- Category pagination visits up to 480 products to return 12 rows. Keep
-- those rows on nearby pages and leave room for same-page stock updates.
-- Do not INCLUDE stock in the index, which would prevent HOT updates.
ALTER TABLE public.sbi_products SET (fillfactor = 75);
CLUSTER public.sbi_products USING sbi_category;
ANALYZE public.sbi_products;
COMMIT;

-- Only on an isolated, freshly seeded P6 writer after commerce-optimize.sql,
-- before cache-watch.sql. Use -v sbi_commerce_lab=on -v shard=0 (or 1).
-- Before reseeding use -v uninstall=on to drop only our ownership constraints.
\set ON_ERROR_STOP on
\if :{?uninstall}
\else
  \set uninstall off
\endif
\if :{?seed_epoch}
\else
  \set seed_epoch 1700000000
\endif
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '3s';
SET LOCAL statement_timeout = '30s';
SET LOCAL sbi.commerce_lab = :'sbi_commerce_lab';
SET LOCAL sbi.shard = :'shard';
DO $guard$
BEGIN
    IF current_setting('sbi.commerce_lab') <> 'on' OR current_setting('sbi.shard') NOT IN ('0','1')
        OR pg_is_in_recovery() OR current_database() <> 'postgres' OR current_user <> 'supabase_admin'
        OR NOT (SELECT relrowsecurity FROM pg_class WHERE oid = 'public.sbi_orders'::regclass)
        OR to_regprocedure('public.sbi_buy(integer,uuid)') IS NULL
    THEN RAISE EXCEPTION 'Expected a disposable P6 writer and a valid shard'; END IF;
    LOCK TABLE public.sbi_products, public.sbi_orders IN ACCESS EXCLUSIVE MODE NOWAIT;
END
$guard$;
\if :uninstall
DO $managed$
BEGIN
    IF EXISTS (
        SELECT FROM pg_constraint WHERE (
          (conrelid='public.sbi_orders'::regclass AND conname='sbi_p6_order_owner')
          OR (conrelid='public.sbi_products'::regclass AND conname='sbi_p6_product_owner'))
          AND obj_description(oid,'pg_constraint') IS DISTINCT FROM 'sbi-p6-shard-' || current_setting('sbi.shard')
    ) THEN RAISE EXCEPTION 'Unexpected constraint owner'; END IF;
END
$managed$;
ALTER TABLE public.sbi_orders DROP CONSTRAINT IF EXISTS sbi_p6_order_owner;
ALTER TABLE public.sbi_products DROP CONSTRAINT IF EXISTS sbi_p6_product_owner;
\else
DO $fixture$
BEGIN
    IF (SELECT count(*) FROM public.sbi_products) <> 50000
       OR EXISTS (SELECT FROM public.sbi_products WHERE id NOT BETWEEN 1 AND 50000
           OR category <> id % 100 OR stock <> 100000 OR name <> 'SKU-' || id)
       OR (SELECT count(*) FROM public.sbi_orders) <> 100000
       OR EXISTS (SELECT FROM generate_series(1,100000) i LEFT JOIN public.sbi_orders o
          ON o.id=md5('seed'||i)::uuid WHERE o.id IS NULL OR o.product<>1+i%50000
          OR o.customer<>md5('sbi-'||(i%1000))::uuid OR o.amount<>100+o.product%9900)
    THEN RAISE EXCEPTION 'Expected original unmodified seed'; END IF;
END
$fixture$;
-- Replace seeded UUIDs with routing-bit UUIDs as well. This ensures that
-- an old order cannot be replayed against a product owned by the other shard.
TRUNCATE public.sbi_orders;
DELETE FROM public.sbi_products WHERE category%2 <> :'shard'::integer;
ALTER TABLE public.sbi_products ADD CONSTRAINT sbi_p6_product_owner CHECK
    (id>0 AND category=id%100 AND category%2=:'shard'::integer);
ALTER TABLE public.sbi_orders ADD CONSTRAINT sbi_p6_order_owner CHECK
    (product>0 AND (product%100)%2=:'shard'::integer AND get_byte(uuid_send(id),15)%2=:'shard'::integer);
SELECT 'sbi-p6-shard-' || :'shard' AS shard_marker \gset
COMMENT ON CONSTRAINT sbi_p6_product_owner ON public.sbi_products IS :'shard_marker';
COMMENT ON CONSTRAINT sbi_p6_order_owner ON public.sbi_orders IS :'shard_marker';
INSERT INTO public.sbi_orders(id,customer,product,amount,placed_at)
SELECT (left(md5('seed'||i),31)||:'shard')::uuid,md5('sbi-'||(i%1000))::uuid,
    1+i%50000,100+(1+i%50000)%9900,to_timestamp(:'seed_epoch'::double precision)-i*interval '1 second'
FROM generate_series(1,100000) i WHERE (1+i%50000)%2=:'shard'::integer;
CLUSTER public.sbi_products USING sbi_category;
ANALYZE public.sbi_products;
ANALYZE public.sbi_orders;
\endif
COMMIT;

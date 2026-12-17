-- -XAt -v sbi_commerce_lab=on -v shard=0 (or 1). Same format as audit.sql.
\set ON_ERROR_STOP on
\set QUIET on
BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL search_path = pg_catalog;
SET LOCAL sbi.commerce_lab = :'sbi_commerce_lab';
SET LOCAL sbi.shard = :'shard';
DO $audit$
DECLARE part integer := current_setting('sbi.shard')::integer;
BEGIN
    IF current_setting('sbi.commerce_lab') <> 'on' OR part NOT IN (0,1)
        OR (SELECT count(*) FROM public.sbi_products)<>25000
        OR EXISTS (SELECT FROM public.sbi_products WHERE category<>id%100 OR category%2<>part)
        OR EXISTS (SELECT FROM public.sbi_orders WHERE product%2<>part OR get_byte(uuid_send(id),15)%2<>part)
        OR EXISTS (SELECT FROM generate_series(1,100000) i LEFT JOIN public.sbi_orders o
          ON o.id=(left(md5('seed'||i),31)||part)::uuid WHERE (1+i%50000)%2=part
          AND (o.id IS NULL OR o.product<>1+i%50000 OR o.customer<>md5('sbi-'||(i%1000))::uuid))
    THEN RAISE EXCEPTION 'Invalid P6 shard or seed'; END IF;
END
$audit$;
SELECT count(*)-50000 AS added_orders, count(*) FILTER (WHERE price<>amount) AS amount_errors
FROM public.sbi_orders o JOIN public.sbi_products p ON p.id=o.product;
SELECT sum(100000-stock) AS stock_debit,count(*) FILTER (WHERE 100000-stock<>coalesce(n,0)-2) AS inventory_errors
FROM public.sbi_products p LEFT JOIN (SELECT product,count(*) n FROM public.sbi_orders GROUP BY product) x ON x.product=p.id;
SELECT application_name,state,sync_state,pg_wal_lsn_diff(sent_lsn,replay_lsn) AS lag_bytes FROM pg_stat_replication;
COMMIT;

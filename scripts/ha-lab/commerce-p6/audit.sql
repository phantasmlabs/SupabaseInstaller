-- Disposable commerce database only. Never run against a project.
\if :{?sbi_commerce_lab}
\else
  \echo 'Provide -v sbi_commerce_lab=on for the disposable P6 lab'
  \quit
\endif
\if :sbi_commerce_lab
\else
  \quit
\endif
SELECT count(*)-100000 AS added_orders, count(*) FILTER (WHERE price<>amount) AS amount_errors FROM public.sbi_orders o JOIN public.sbi_products p ON p.id=o.product;
SELECT sum(100000-stock) AS stock_debit,count(*) FILTER (WHERE 100000-stock<>coalesce(n,0)-2) AS inventory_errors FROM public.sbi_products p LEFT JOIN (SELECT product,count(*) n FROM public.sbi_orders GROUP BY product) x ON x.product=p.id;
SELECT application_name,state,sync_state,pg_wal_lsn_diff(sent_lsn,replay_lsn) AS lag_bytes FROM pg_stat_replication;

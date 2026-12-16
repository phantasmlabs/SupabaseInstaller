-- Run on the seeded lab writer or on a caught-up physical replica.
-- Only the two reads execute. There is deliberately no call to sbi_buy.
\set ON_ERROR_STOP on
BEGIN READ ONLY;
SET LOCAL search_path = pg_catalog;
SET LOCAL statement_timeout = '5s';
SET LOCAL lock_timeout = '500ms';
SET LOCAL ROLE authenticated;
SET LOCAL row_security = on;
SELECT set_config('request.jwt.claims',
                  json_build_object('sub', md5('sbi-42')::uuid, 'role', 'authenticated')::text, true)
  AS fixture_claims \gset
DO $rls$
BEGIN
  IF NOT row_security_active('public.sbi_orders'::regclass)
      OR auth.uid() IS DISTINCT FROM md5('sbi-42')::uuid THEN
    RAISE EXCEPTION 'Expected active customer RLS and matching fixture identity';
  END IF;
END
$rls$;
EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON)
SELECT * FROM public.sbi_products WHERE category = 42 ORDER BY id LIMIT 12 OFFSET 468;
EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON)
SELECT * FROM public.sbi_orders ORDER BY placed_at DESC LIMIT 10;
ROLLBACK;

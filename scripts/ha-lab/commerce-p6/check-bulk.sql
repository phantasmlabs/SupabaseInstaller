-- Use only after opt-in installation in the disposable, idle commerce lab.
-- Roll back both order data and the protected queue on success or failure.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '15s';
DO $test$
DECLARE
    a uuid := gen_random_uuid();
    b uuid := gen_random_uuid();
    x uuid := gen_random_uuid();
    expected text;
    actual text;
BEGIN
    IF current_user <> 'supabase_admin' OR NOT sbi_readcache.commerce_eligible()
       OR NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid='public.sbi_orders'::regclass
                      AND tgname='sbi_p6_insert') THEN RAISE EXCEPTION 'missing bulk fixture'; END IF;
    LOCK TABLE public.sbi_orders IN SHARE ROW EXCLUSIVE MODE;
    LOCK TABLE sbi_readcache.pending IN EXCLUSIVE MODE;
    DELETE FROM sbi_readcache.pending;
    INSERT INTO public.sbi_orders(id,customer,product,amount)
        SELECT gen_random_uuid(),u,1,101 FROM unnest(ARRAY[a,a,b]) u;
    SELECT string_agg(DISTINCT u::text,',') INTO expected FROM unnest(ARRAY[a,b]) u;
    SELECT marker INTO STRICT actual FROM sbi_readcache.pending;
    IF actual<>expected THEN RAISE EXCEPTION 'incomplete or duplicate events'; END IF;
    INSERT INTO public.sbi_orders(id,customer,product,amount) VALUES (x,b,1,101);
    SELECT marker INTO STRICT actual FROM sbi_readcache.pending;
    IF actual<>'o' THEN RAISE EXCEPTION 'bucket collision lost a change'; END IF;
    DELETE FROM sbi_readcache.pending;
    INSERT INTO public.sbi_orders SELECT * FROM public.sbi_orders WHERE false;
    IF EXISTS (SELECT FROM sbi_readcache.pending) THEN RAISE EXCEPTION 'empty statement published'; END IF;
    UPDATE public.sbi_orders SET customer=a WHERE id=x;
    SELECT marker INTO STRICT actual FROM sbi_readcache.pending;
    IF actual<>'o' THEN RAISE EXCEPTION 'owner change not fenced'; END IF;
    DELETE FROM sbi_readcache.pending;
    DELETE FROM public.sbi_orders WHERE id=x;
    SELECT marker INTO STRICT actual FROM sbi_readcache.pending;
    IF actual<>a::text THEN RAISE EXCEPTION 'delete not fenced'; END IF;
    DELETE FROM sbi_readcache.pending;
    INSERT INTO public.sbi_orders(id,customer,product,amount)
        SELECT gen_random_uuid(),gen_random_uuid(),1,101 FROM generate_series(1,257);
    SELECT marker INTO STRICT actual FROM sbi_readcache.pending;
    IF actual<>'o' THEN RAISE EXCEPTION 'large change not fenced'; END IF;
    ALTER TABLE public.sbi_orders DISABLE TRIGGER sbi_p6_insert;
    IF sbi_readcache.commerce_eligible() THEN RAISE EXCEPTION 'disabled trigger not detected'; END IF;
END
$test$;
ROLLBACK;

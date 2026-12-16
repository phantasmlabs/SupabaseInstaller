-- Disposable P3 fixture only. No changes survive rollback.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '15s';
SET LOCAL request.jwt.claims = '{}';
DO $test$
DECLARE
    alice text := gen_random_uuid()::text;
    bob text := gen_random_uuid()::text;
    a text := gen_random_uuid()::text;
    b text := gen_random_uuid()::text;
    c text := gen_random_uuid()::text;
    d text := gen_random_uuid()::text;
    result text[];
    available int;
BEGIN
    IF NOT sbi_readcache.commerce_eligible() OR EXISTS (
        SELECT FROM (VALUES ('anon'),('authenticated'),('service_role'),('authenticator')) t(who)
        WHERE has_function_privilege(who,'sbi_readcache.buy_batch(text[],integer[],text[])','EXECUTE')
    ) OR NOT has_function_privilege('authenticated','public.sbi_buy(integer,uuid)','EXECUTE')
    THEN RAISE EXCEPTION 'Unexpected P3 grant or fixture'; END IF;
    SELECT stock INTO STRICT available FROM public.sbi_products WHERE id=43 FOR UPDATE;
    UPDATE public.sbi_products SET stock=2 WHERE id=42;
    BEGIN
        PERFORM public.sbi_buy(42,a::uuid);
        RAISE EXCEPTION 'anonymous purchase accepted';
    EXCEPTION WHEN raise_exception THEN
        IF SQLERRM <> 'unauthorized' THEN RAISE; END IF;
    END;
    -- A duplicated order consumes its original slot only. A depleted SKU
    -- never rolls back a successful purchase of an unrelated SKU.
    SELECT array_agg(status ORDER BY ord) INTO result
    FROM sbi_readcache.buy_batch(
        ARRAY[alice,alice,bob,bob,alice,bob,bob,alice],
        ARRAY[42,42,42,42,42,43,43,-1],
        ARRAY[a,a,a,b,c,d,b,gen_random_uuid()::text]
    ) WITH ORDINALITY AS batch(status,ord);
    IF result IS DISTINCT FROM ARRAY['ok','ok','conflict','ok','unavailable','ok','conflict','unavailable']
    THEN RAISE EXCEPTION 'Unexpected partial batch outcomes %',result; END IF;
    SELECT array_agg(status ORDER BY ord) INTO result FROM sbi_readcache.buy_batch(
        ARRAY[bob,alice,alice,bob], ARRAY[42,43,42,43], ARRAY[a,a,a,d]
    ) WITH ORDINALITY AS batch(status,ord);
    IF result IS DISTINCT FROM ARRAY['conflict','conflict','ok','ok']
    THEN RAISE EXCEPTION 'Unexpected replay outcomes %',result; END IF;
    PERFORM set_config('request.jwt.claims',json_build_object('sub',alice)::text,true);
    IF public.sbi_buy(42,a::uuid) IS DISTINCT FROM a::uuid THEN RAISE EXCEPTION 'RPC replay failed'; END IF;
    BEGIN
        PERFORM public.sbi_buy(42,b::uuid);
        RAISE EXCEPTION 'RPC accepted a different owner';
    EXCEPTION WHEN unique_violation THEN NULL;
    END;
    BEGIN
        PERFORM public.sbi_buy(42,c::uuid);
        RAISE EXCEPTION 'RPC accepted an out-of-stock item';
    EXCEPTION WHEN no_data_found THEN NULL;
    END;
    BEGIN
        PERFORM sbi_readcache.buy_batch(ARRAY[alice],ARRAY[42,43],ARRAY[c]);
        RAISE EXCEPTION 'unequal array lengths accepted';
    EXCEPTION WHEN invalid_parameter_value THEN NULL;
    END;
    BEGIN
        PERFORM sbi_readcache.buy_batch(array_fill(alice,ARRAY[257]),array_fill(43,ARRAY[257]),array_fill(a,ARRAY[257]));
        RAISE EXCEPTION 'oversized batch accepted';
    EXCEPTION WHEN invalid_parameter_value THEN NULL;
    END;
    IF (SELECT stock FROM public.sbi_products WHERE id=42) <> 0
        OR (SELECT stock FROM public.sbi_products WHERE id=43) <> available-1
        OR (SELECT count(*) FROM public.sbi_orders o JOIN public.sbi_products p ON p.id=o.product
            WHERE o.id IN (a::uuid,b::uuid,d::uuid) AND o.amount=p.price) <> 3
        OR EXISTS (SELECT FROM public.sbi_orders WHERE id=c::uuid)
    THEN RAISE EXCEPTION 'Stock, inserted orders or amount mismatch'; END IF;
END
$test$;
SET LOCAL ROLE sbi_batch_writer;
DO $test$
BEGIN
    IF (SELECT status FROM sbi_readcache.buy_batch(
            ARRAY[gen_random_uuid()::text],ARRAY[43],ARRAY[gen_random_uuid()::text])) IS DISTINCT FROM 'ok'
    THEN RAISE EXCEPTION 'dedicated account cannot buy'; END IF;
    BEGIN
        PERFORM * FROM public.sbi_orders LIMIT 1;
        RAISE EXCEPTION 'batch writer can read raw orders';
    EXCEPTION WHEN insufficient_privilege THEN NULL;
    END;
END
$test$;
ROLLBACK;

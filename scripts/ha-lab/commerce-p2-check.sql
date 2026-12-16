-- Only run against the P2 commerce test fixture. No change survives rollback.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '10s';
SET LOCAL request.jwt.claims = '{}';
DO $check$
DECLARE
    oid uuid := gen_random_uuid();
    before_stock int;
BEGIN
    IF NOT sbi_readcache.commerce_eligible() THEN RAISE EXCEPTION 'missing P2 fixture'; END IF;
    SELECT stock INTO STRICT before_stock FROM public.sbi_products WHERE id=42 FOR UPDATE;
    BEGIN
        PERFORM public.sbi_buy(42,oid);
        RAISE EXCEPTION 'anonymous purchase accepted';
    EXCEPTION WHEN raise_exception THEN
        IF SQLERRM <> 'unauthorized' THEN RAISE; END IF;
    END;
    PERFORM set_config('request.jwt.claims',json_build_object('sub',gen_random_uuid())::text,true);
    IF public.sbi_buy(42,oid) IS DISTINCT FROM oid THEN RAISE EXCEPTION 'wrong purchase id'; END IF;
    BEGIN
        PERFORM public.sbi_buy(42,oid);
        RAISE EXCEPTION 'duplicate purchase accepted';
    EXCEPTION WHEN unique_violation THEN NULL;
    END;
    IF (SELECT stock FROM public.sbi_products WHERE id=42) <> before_stock-1 THEN
        RAISE EXCEPTION 'duplicate debited stock';
    END IF;
    UPDATE public.sbi_products SET stock=0 WHERE id=42;
    BEGIN
        PERFORM public.sbi_buy(42,gen_random_uuid());
        RAISE EXCEPTION 'sold out purchase accepted';
    EXCEPTION WHEN no_data_found THEN NULL;
    END;
END
$check$;
ROLLBACK;

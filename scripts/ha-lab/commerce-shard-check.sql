-- Isolated worker-0 checks. No call through dblink here: the local transaction rolls back.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path=pg_catalog;
CREATE FUNCTION sbi_data.fail_after_debit() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE EXCEPTION 'synthetic insert failure';
END $$;
CREATE TRIGGER fail_after_debit BEFORE INSERT ON sbi_data.orders
    FOR EACH ROW EXECUTE FUNCTION sbi_data.fail_after_debit();
DO $atomic$
DECLARE buyer uuid := gen_random_uuid(); oid uuid := '00000000-0000-0000-0000-000000000042';
BEGIN
    IF NOT sbi_data.reserve(buyer,42,oid) THEN RAISE EXCEPTION 'first reservation failed'; END IF;
    IF sbi_data.reserve(buyer,43,oid) THEN
        RAISE EXCEPTION 'route reservation mismatch';
    END IF;
    BEGIN
        PERFORM sbi_data.purchase(buyer,42,oid);
        RAISE EXCEPTION 'broken insert accepted';
    EXCEPTION WHEN raise_exception THEN
        IF SQLERRM <> 'synthetic insert failure' THEN RAISE; END IF;
    END;
    IF (SELECT stock FROM sbi_data.products WHERE id=42) <> 100000
       OR EXISTS (SELECT FROM sbi_data.orders WHERE id=oid) THEN
        RAISE EXCEPTION 'partial transaction survived';
    END IF;
    DROP TRIGGER fail_after_debit ON sbi_data.orders;
    UPDATE sbi_data.products SET stock=1 WHERE id=42;
    IF sbi_data.purchase(buyer,42,oid) IS DISTINCT FROM 'ok' THEN RAISE EXCEPTION 'retry failed'; END IF;
    IF sbi_data.purchase(buyer,42,oid) IS DISTINCT FROM 'ok' THEN RAISE EXCEPTION 'replay failed'; END IF;
    IF sbi_data.purchase(buyer,42,gen_random_uuid()) IS DISTINCT FROM 'unavailable'
       OR (SELECT stock FROM sbi_data.products WHERE id=42) <> 0 THEN
        RAISE EXCEPTION 'oversold stock';
    END IF;
    IF has_schema_privilege('authenticated','sbi_data','USAGE')
       OR has_schema_privilege('authenticated','sbi_routes','USAGE')
       OR has_table_privilege('sbi_worker','sbi_data.orders','INSERT,DELETE,UPDATE,TRUNCATE')
       OR has_function_privilege('anon','public.sbi_buy(integer,uuid)','EXECUTE') THEN
        RAISE EXCEPTION 'unexpected grants';
    END IF;
END
$atomic$;
ROLLBACK;

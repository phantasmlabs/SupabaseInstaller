-- Idle isolated P6 commerce fixture only. Restore data and cursor on exit.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path=pg_catalog;
SET LOCAL lock_timeout='3s';
SET LOCAL statement_timeout='15s';
DO $check$
DECLARE n bigint; events text; original int;
BEGIN
    IF current_user <> 'supabase_admin' OR NOT sbi_readcache.commerce_eligible()
        OR to_regclass('sbi_readcache.p6_inventory') IS NULL THEN RAISE EXCEPTION 'missing stock fixture'; END IF;
    LOCK TABLE public.sbi_products IN SHARE ROW EXCLUSIVE MODE;
    LOCK TABLE sbi_readcache.pending IN EXCLUSIVE MODE;
    DELETE FROM sbi_readcache.pending;
    SELECT coalesce(max(seq),0) INTO n FROM sbi_readcache.batches;
    SELECT stock INTO STRICT original FROM public.sbi_products WHERE id=42;
    UPDATE public.sbi_products SET stock=stock-1 WHERE id IN (42,43);
    IF (SELECT count(*) FROM sbi_readcache.pending)<>1 THEN RAISE EXCEPTION 'events not merged'; END IF;
    -- Simulate an older ID list draining after a newer update.
    INSERT INTO sbi_readcache.pending(bucket,marker) VALUES (1048577,'s42');
    events := sbi_readcache.collect(n);
    IF strpos(events, '42:'||(original-1)::text)=0 OR strpos(events,'s')>0
       OR strpos(events,'43:')=0 THEN RAISE EXCEPTION 'stock projection mismatch %',events; END IF;
    n:=n+1;
    UPDATE public.sbi_products SET stock=stock-1 WHERE id=42;
    UPDATE public.sbi_products SET stock=stock-1 WHERE id=42;
    events := sbi_readcache.collect(n);
    IF events<>(n+1)::text||'|42:'||(original-3)::text THEN RAISE EXCEPTION 'lost update %',events; END IF;
    n:=n+1;
    UPDATE public.sbi_products SET price=price+1 WHERE id=42;
    IF sbi_readcache.collect(n)<>(n+1)::text||'|p' THEN RAISE EXCEPTION 'stale price'; END IF;
    UPDATE public.sbi_products SET stock=stock WHERE false;
    IF EXISTS (SELECT FROM sbi_readcache.pending) THEN RAISE EXCEPTION 'empty update'; END IF;
    UPDATE public.sbi_products SET stock=stock WHERE id<=257;
    IF (SELECT marker FROM sbi_readcache.pending) IS DISTINCT FROM 'p' THEN RAISE EXCEPTION 'unbounded update'; END IF;
    ALTER TABLE public.sbi_products DISABLE TRIGGER sbi_cache_update;
    IF sbi_readcache.commerce_eligible() THEN RAISE EXCEPTION 'disabled trigger undetected'; END IF;
END
$check$;
ROLLBACK;

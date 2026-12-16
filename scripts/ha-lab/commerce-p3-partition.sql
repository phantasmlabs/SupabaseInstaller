-- Optional storage layout for an EMPTY disposable commerce database only.
-- Run as supabase_admin with -v sbi_commerce_lab=on BEFORE the first seed.
-- Then run the normal seed, optimize, cache-watch, P2 and P3 scripts.
-- This does not migrate a live table or introduce extra database writers.
\set ON_ERROR_STOP on
\if :{?sbi_commerce_lab}
\else
\set sbi_commerce_lab off
\endif
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '15s';
SET LOCAL sbi.commerce_lab = :'sbi_commerce_lab';
DO $guard$
BEGIN
    IF current_setting('sbi.commerce_lab') <> 'on' OR pg_is_in_recovery()
       OR current_database()<>'postgres' OR current_user<>'supabase_admin'
       OR to_regclass('public.sbi_products') IS NOT NULL
       OR to_regclass('public.sbi_orders') IS NOT NULL
       OR to_regnamespace('sbi_lab_partitions') IS NOT NULL THEN
        RAISE EXCEPTION 'An empty commerce lab on the writer and explicit opt-in are required';
    END IF;
END
$guard$;

CREATE SCHEMA sbi_lab_partitions;
REVOKE ALL ON SCHEMA sbi_lab_partitions FROM PUBLIC, anon, authenticated, service_role, authenticator;
CREATE TABLE public.sbi_products(
    id int PRIMARY KEY, category int NOT NULL, name text NOT NULL,
    price int NOT NULL, stock int NOT NULL CHECK(stock>=0), description text NOT NULL
);
CREATE TABLE public.sbi_orders(
    id uuid NOT NULL, customer uuid NOT NULL, product int NOT NULL REFERENCES public.sbi_products(id),
    amount int NOT NULL, placed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(id,customer)
) PARTITION BY HASH(customer);
ALTER TABLE public.sbi_orders ENABLE ROW LEVEL SECURITY;
COMMENT ON TABLE public.sbi_orders IS 'sbi-lab-order-hash-v1';

-- A partitioned primary key must contain customer. Reserve each UUID once
-- across all partitions as part of the same transaction, without copying
-- order data. A local PK alone would allow two users to share an order ID.
CREATE TABLE sbi_lab_partitions.ids(id uuid PRIMARY KEY, part oid NOT NULL);
REVOKE ALL ON sbi_lab_partitions.ids FROM PUBLIC, anon, authenticated, service_role, authenticator;
CREATE FUNCTION sbi_lab_partitions.maintain_ids() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='TRUNCATE' THEN
        DELETE FROM sbi_lab_partitions.ids WHERE part=TG_RELID;
        -- A direct leaf TRUNCATE does not fire the parent's statement trigger.
        PERFORM pg_notify('sbi_cache_ddl','');
    ELSIF TG_OP='DELETE' THEN
        DELETE FROM sbi_lab_partitions.ids WHERE id=OLD.id AND part=TG_RELID;
    ELSIF TG_OP='UPDATE' THEN
        IF OLD.id<>NEW.id THEN
            UPDATE sbi_lab_partitions.ids SET id=NEW.id WHERE id=OLD.id AND part=TG_RELID;
            IF NOT FOUND THEN RAISE EXCEPTION 'Missing global order ID'; END IF;
        END IF;
    ELSE
        INSERT INTO sbi_lab_partitions.ids VALUES (NEW.id,TG_RELID);
    END IF;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION sbi_lab_partitions.maintain_ids() FROM PUBLIC, anon, authenticated, service_role, authenticator;
CREATE TRIGGER sbi_order_id AFTER INSERT OR UPDATE OR DELETE ON public.sbi_orders
    FOR EACH ROW EXECUTE FUNCTION sbi_lab_partitions.maintain_ids();

DO $parts$
DECLARE child text;
BEGIN
    FOR i IN 0..15 LOOP
        child := 'orders_'||i;
        EXECUTE format('CREATE TABLE sbi_lab_partitions.%I PARTITION OF public.sbi_orders
                        FOR VALUES WITH (MODULUS 16, REMAINDER %s)',child,i);
        EXECUTE format('ALTER TABLE sbi_lab_partitions.%I ENABLE ROW LEVEL SECURITY',child);
        EXECUTE format('REVOKE ALL ON sbi_lab_partitions.%I FROM PUBLIC, anon, authenticated, service_role, authenticator',child);
        EXECUTE format('CREATE TRIGGER sbi_order_leaf_clear AFTER TRUNCATE ON sbi_lab_partitions.%I
                        FOR EACH STATEMENT EXECUTE FUNCTION sbi_lab_partitions.maintain_ids()',child);
    END LOOP;
END
$parts$;
COMMIT;

-- Standalone, empty commerce lab. Run once on EACH independent PostgreSQL writer.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path=pg_catalog;
SET LOCAL sbi.lab=:'sbi_commerce_lab';
SET LOCAL sbi.shard=:'shard';
DO $guard$
BEGIN
    IF current_setting('sbi.lab') <> 'on' OR pg_is_in_recovery()
       OR current_database()<>'postgres' OR current_user<>'supabase_admin'
       OR current_setting('sbi.shard') NOT IN ('0','1','2')
       OR to_regclass('public.sbi_orders') IS NOT NULL
       OR to_regclass('public.sbi_products') IS NOT NULL THEN
        RAISE EXCEPTION 'Requires an empty, disposable commerce shard and explicit opt-in';
    END IF;
END
$guard$;
CREATE ROLE sbi_worker LOGIN NOINHERIT PASSWORD :'worker_password';
CREATE SCHEMA sbi_data;
REVOKE ALL ON SCHEMA sbi_data FROM PUBLIC;
GRANT USAGE ON SCHEMA sbi_data TO sbi_worker;
CREATE TABLE sbi_data.products (
    id int PRIMARY KEY CHECK (id>0), category int NOT NULL CHECK (category=id%100 AND category%3=:shard),
    name text NOT NULL, price int NOT NULL, stock int NOT NULL CHECK(stock>=0), description text NOT NULL
) WITH (fillfactor=75);
CREATE INDEX ON sbi_data.products(category,id);
CREATE TABLE sbi_data.orders (
    id uuid PRIMARY KEY, customer uuid NOT NULL, product int NOT NULL REFERENCES sbi_data.products,
    amount int NOT NULL, placed_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON sbi_data.orders(customer,placed_at DESC,id);
-- A durable routing claim reserves an order ID for one buyer and one SKU.
-- It is not a sale. Failure after the claim leaves no order or inventory debit.
CREATE TABLE sbi_data.claims (
    id uuid PRIMARY KEY CHECK (get_byte(uuid_send(id),0)%3=:shard),
    customer uuid NOT NULL, product int NOT NULL CHECK (product>0)
);
GRANT SELECT ON sbi_data.products, sbi_data.orders TO sbi_worker;
INSERT INTO sbi_data.products
    SELECT i,i%100,'SKU-'||i,100+i%9900,100000,repeat(md5(i::text),6)
    FROM generate_series(1,50000)i WHERE i%100%3=:shard;
INSERT INTO sbi_data.orders
    SELECT md5('seed'||i)::uuid, md5('sbi-'||(i%1000))::uuid,p.id,p.price,now()-i*interval '1 second'
    FROM generate_series(1,100000)i JOIN sbi_data.products p ON p.id=1+i%50000;
INSERT INTO sbi_data.claims
    SELECT md5('seed'||i)::uuid,md5('sbi-'||(i%1000))::uuid,1+i%50000
    FROM generate_series(1,100000)i WHERE get_byte(uuid_send(md5('seed'||i)::uuid),0)%3=:shard;
ANALYZE sbi_data.products;
ANALYZE sbi_data.orders;

CREATE FUNCTION sbi_data.reserve(buyer uuid,sku int,oid uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER STRICT SET search_path=pg_catalog AS $$
BEGIN
    INSERT INTO sbi_data.claims VALUES (oid,buyer,sku) ON CONFLICT (id) DO NOTHING;
    RETURN EXISTS (SELECT FROM sbi_data.claims c WHERE c.id=oid AND c.customer=buyer AND c.product=sku);
END $$;

-- The only order mutation and its stock debit are one transaction on the SKU owner.
CREATE FUNCTION sbi_data.purchase(buyer uuid,sku int,oid uuid) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER STRICT SET search_path=pg_catalog AS $$
DECLARE cost int; prior sbi_data.orders;
BEGIN
    PERFORM pg_advisory_xact_lock(1524136086,uuid_hash(oid));
    SELECT * INTO prior FROM sbi_data.orders WHERE id=oid;
    IF FOUND THEN
        RETURN CASE WHEN prior.customer=buyer AND prior.product=sku THEN 'ok' ELSE 'conflict' END;
    END IF;
    UPDATE sbi_data.products SET stock=stock-1 WHERE id=sku AND stock>0 RETURNING price INTO cost;
    IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    INSERT INTO sbi_data.orders(id,customer,product,amount) VALUES(oid,buyer,sku,cost);
    RETURN 'ok';
END $$;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA sbi_data FROM PUBLIC;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA sbi_data TO sbi_worker;
COMMIT;

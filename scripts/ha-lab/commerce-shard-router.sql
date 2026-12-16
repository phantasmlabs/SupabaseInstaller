-- Install the same public REST surface on each of the three disposable writers.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL search_path=pg_catalog;
SET LOCAL sbi.lab=:'sbi_commerce_lab';
SET LOCAL sbi.worker_password=:'worker_password';
DO $guard$
BEGIN
    IF current_setting('sbi.lab') <> 'on' OR pg_is_in_recovery()
       OR current_database()<>'postgres' OR current_user<>'supabase_admin'
       OR to_regclass('sbi_data.claims') IS NULL THEN
        RAISE EXCEPTION 'Requires commerce-shard-worker.sql on a disposable shard';
    END IF;
END
$guard$;
CREATE ROLE anon;
CREATE ROLE authenticated;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD :'api_password';
GRANT anon,authenticated TO authenticator;
CREATE ROLE sbi_router NOLOGIN;
CREATE SCHEMA sbi_routes;
REVOKE ALL ON SCHEMA sbi_routes FROM PUBLIC;
GRANT USAGE ON SCHEMA sbi_routes TO sbi_router;
CREATE EXTENSION postgres_fdw SCHEMA sbi_routes;
CREATE EXTENSION dblink SCHEMA sbi_routes;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA sbi_routes FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sbi_routes.dblink_connect(text,text),
    sbi_routes.dblink_get_connections(),sbi_routes.dblink(text,text),
    sbi_routes.dblink_disconnect(text) TO sbi_router;

CREATE TABLE sbi_routes.products (
    id int, category int, name text, price int, stock int, description text
) PARTITION BY LIST(category);
DO $routes$
DECLARE categories text; server_name text;
BEGIN
    FOR i IN 0..2 LOOP
        server_name := 'shard'||i;
        -- These hostnames are aliases on the isolated per-run Docker network.
        EXECUTE format('CREATE SERVER %I FOREIGN DATA WRAPPER postgres_fdw
                        OPTIONS(host %L, dbname ''postgres'', connect_timeout ''2'')',
                        server_name,server_name);
        EXECUTE format('CREATE USER MAPPING FOR sbi_router SERVER %I
                        OPTIONS(user ''sbi_worker'',password %L)',server_name,current_setting('sbi.worker_password'));
        EXECUTE format('GRANT USAGE ON FOREIGN SERVER %I TO sbi_router',server_name);
        SELECT string_agg(n::text,',') INTO categories FROM generate_series(i,99,3)n;
        EXECUTE format('CREATE FOREIGN TABLE sbi_routes.products_%s
                        PARTITION OF sbi_routes.products FOR VALUES IN (%s)
                        SERVER %I OPTIONS(schema_name ''sbi_data'',table_name ''products'')',
                        i,categories,server_name);
        EXECUTE format('CREATE FOREIGN TABLE sbi_routes.orders_%s
                        (id uuid,customer uuid,product int,amount int,placed_at timestamptz)
                        SERVER %I OPTIONS(schema_name ''sbi_data'',table_name ''orders'')',
                        i,server_name);
    END LOOP;
END
$routes$;
GRANT SELECT ON ALL TABLES IN SCHEMA sbi_routes TO sbi_router;
GRANT USAGE ON SCHEMA public TO authenticated;
CREATE VIEW public.sbi_products AS SELECT * FROM sbi_routes.products;
ALTER VIEW public.sbi_products OWNER TO sbi_router;
-- Every branch limits rows to the verified PostgREST subject. Fetch at most
-- ten per writer before the final merge. A missing writer fails the whole read.
CREATE VIEW public.sbi_orders WITH (security_barrier=true) AS
    (SELECT * FROM sbi_routes.orders_0 WHERE customer=(SELECT (current_setting('request.jwt.claims',true)::jsonb->>'sub')::uuid)
        ORDER BY placed_at DESC,id LIMIT 10)
    UNION ALL
    (SELECT * FROM sbi_routes.orders_1 WHERE customer=(SELECT (current_setting('request.jwt.claims',true)::jsonb->>'sub')::uuid)
        ORDER BY placed_at DESC,id LIMIT 10)
    UNION ALL
    (SELECT * FROM sbi_routes.orders_2 WHERE customer=(SELECT (current_setting('request.jwt.claims',true)::jsonb->>'sub')::uuid)
        ORDER BY placed_at DESC,id LIMIT 10)
    ORDER BY placed_at DESC,id LIMIT 10;
ALTER VIEW public.sbi_orders OWNER TO sbi_router;
GRANT SELECT ON public.sbi_products,public.sbi_orders TO authenticated;

-- A timeout can hide a committed sale. This read never reserves a route or
-- modifies stock. Do not reveal a different user's order or another SKU.
CREATE FUNCTION public.sbi_receipt(sku int,oid uuid) RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE buyer uuid:=(current_setting('request.jwt.claims',true)::jsonb->>'sub')::uuid;
        placed boolean;
BEGIN
    IF buyer IS NULL OR sku IS NULL OR sku NOT BETWEEN 1 AND 50000 OR oid IS NULL THEN
        RAISE EXCEPTION 'Invalid receipt' USING ERRCODE='22023';
    END IF;
    EXECUTE format('SELECT EXISTS (SELECT FROM sbi_routes.orders_%s
                            WHERE id=$1 AND customer=$2 AND product=$3)',sku%100%3)
        INTO placed USING oid,buyer,sku;
    RETURN placed;
END $$;
ALTER FUNCTION public.sbi_receipt(int,uuid) OWNER TO sbi_router;
REVOKE ALL ON FUNCTION public.sbi_receipt(int,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.sbi_receipt(int,uuid) TO authenticated;

-- dblink sends one typed, autocommitted statement per step. Never replay
-- on transport errors. The same ID can be safely resubmitted by the same user.
CREATE FUNCTION sbi_routes.run_on(shard int,statement_text text) RETURNS text
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE conn text:='shard'||shard; result text;
BEGIN
    IF NOT (conn=ANY(coalesce(sbi_routes.dblink_get_connections(),'{}'))) THEN
        PERFORM sbi_routes.dblink_connect(conn,conn);
    END IF;
    SELECT value INTO STRICT result FROM sbi_routes.dblink(conn,statement_text) AS reply(value text);
    RETURN result;
EXCEPTION WHEN OTHERS THEN
    IF conn=ANY(coalesce(sbi_routes.dblink_get_connections(),'{}')) THEN
        PERFORM sbi_routes.dblink_disconnect(conn);
    END IF;
    RAISE;
END $$;
REVOKE ALL ON FUNCTION sbi_routes.run_on(int,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION sbi_routes.run_on(int,text) TO sbi_router;

CREATE FUNCTION public.sbi_buy(sku int,oid uuid) RETURNS uuid
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE buyer uuid:=(current_setting('request.jwt.claims',true)::jsonb->>'sub')::uuid;
        result text;
BEGIN
    IF current_setting('transaction_read_only')::boolean THEN RAISE read_only_sql_transaction; END IF;
    IF buyer IS NULL OR sku IS NULL OR sku NOT BETWEEN 1 AND 50000 OR oid IS NULL THEN
        RAISE EXCEPTION 'Invalid purchase' USING ERRCODE='22023';
    END IF;
    IF NOT sbi_routes.run_on(get_byte(uuid_send(oid),0)%3,
        format('SELECT sbi_data.reserve(%L,%s,%L)',buyer,sku,oid))::boolean THEN
        RAISE unique_violation USING MESSAGE='Order conflict';
    END IF;
    result := sbi_routes.run_on(sku%100%3,format('SELECT sbi_data.purchase(%L,%s,%L)',buyer,sku,oid));
    IF result='conflict' THEN RAISE unique_violation USING MESSAGE='Order conflict'; END IF;
    IF result<>'ok' THEN RAISE no_data_found USING MESSAGE='Out of stock'; END IF;
    RETURN oid;
END $$;
ALTER FUNCTION public.sbi_buy(int,uuid) OWNER TO sbi_router;
REVOKE ALL ON FUNCTION public.sbi_buy(int,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.sbi_buy(int,uuid) TO authenticated;
COMMIT;

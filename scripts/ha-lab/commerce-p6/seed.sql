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
BEGIN;
CREATE SCHEMA IF NOT EXISTS auth;
CREATE OR REPLACE FUNCTION auth.uid() RETURNS uuid LANGUAGE sql STABLE AS $$
 SELECT CASE WHEN nullif(current_setting('request.jwt.claims', true), '') IS NULL
 THEN nullif(current_setting('request.jwt.claim.sub', true), '')
 ELSE nullif(current_setting('request.jwt.claims', true)::jsonb ->> 'sub', '') END::uuid
$$;
GRANT USAGE ON SCHEMA auth, public TO authenticated;
CREATE TABLE IF NOT EXISTS public.sbi_products(id int PRIMARY KEY,category int NOT NULL,name text NOT NULL,price int NOT NULL,stock int NOT NULL CHECK(stock>=0),description text NOT NULL);
CREATE INDEX IF NOT EXISTS sbi_category ON public.sbi_products(category,id);
CREATE TABLE IF NOT EXISTS public.sbi_orders(id uuid PRIMARY KEY,customer uuid NOT NULL,product int NOT NULL REFERENCES public.sbi_products(id),amount int NOT NULL,placed_at timestamptz NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS sbi_recent ON public.sbi_orders(customer,placed_at DESC);
ALTER TABLE public.sbi_orders ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS customer_orders ON public.sbi_orders;
CREATE POLICY customer_orders ON public.sbi_orders FOR SELECT TO authenticated USING(customer=(SELECT auth.uid()));
GRANT SELECT ON public.sbi_products, public.sbi_orders TO authenticated;
CREATE OR REPLACE FUNCTION public.sbi_buy(sku int,oid uuid) RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE buyer uuid := auth.uid(); cost int;
BEGIN
 IF buyer IS NULL THEN RAISE EXCEPTION 'unauthorized'; END IF;
 UPDATE public.sbi_products SET stock=stock-1 WHERE id=sku AND stock>0 RETURNING price INTO STRICT cost;
 INSERT INTO public.sbi_orders(id,customer,product,amount) VALUES (oid,buyer,sku,cost);
 RETURN oid;
END $$;
REVOKE ALL ON FUNCTION public.sbi_buy(int,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.sbi_buy(int,uuid) TO authenticated;
TRUNCATE public.sbi_orders,public.sbi_products;
INSERT INTO public.sbi_products SELECT i,i%100,'SKU-'||i,100+i%9900,100000,repeat(md5(i::text),6) FROM generate_series(1,50000)i;
INSERT INTO public.sbi_orders SELECT md5('seed'||i)::uuid,md5('sbi-'||(i%1000))::uuid,1+i%50000,100+(1+i%50000)%9900,now()-i*interval '1 second' FROM generate_series(1,100000)i;
ANALYZE public.sbi_orders;
ANALYZE public.sbi_products;
NOTIFY pgrst,'reload schema';
COMMIT;

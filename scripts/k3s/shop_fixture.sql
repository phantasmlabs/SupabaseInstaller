BEGIN;
create schema sbi_shop_example;
revoke all on schema sbi_shop_example from public,anon,authenticated,service_role;
create table sbi_shop_example.products(id int primary key,category int,price int,stock int);
create index on sbi_shop_example.products(category,id);
insert into sbi_shop_example.products select i,i%100,100+i%2000,1000 from generate_series(1,50000)i;
create table sbi_shop_example.orders(id bigint generated always as identity primary key, buyer int, product int);
create index on sbi_shop_example.orders(buyer,id desc);
insert into sbi_shop_example.orders(buyer,product) select i%1000,1+i%50000 from generate_series(1,100000)i;
analyze sbi_shop_example.orders; analyze sbi_shop_example.products;
create function public.sbi_shop_example(op int, sku int) returns jsonb language plpgsql security definer set search_path=pg_catalog,sbi_shop_example as $$
declare claims jsonb:=current_setting('request.jwt.claims')::jsonb; u int:=(claims->>'shop_user')::int; result jsonb;
begin
if (claims->>'shop_run') is distinct from 'sbi_shop_example' or u is null or u not between 0 and 999 or sku is null or sku not between 1 and 50000 then raise exception 'invalid fixture';end if;
if op=0 then select jsonb_agg(t) into result from (select id,price,stock from products where category=sku%100 order by id offset ((sku/100)%20)*20 limit 20)t;
elsif op=1 then select jsonb_agg(t) into result from (select id,buyer,product from orders where buyer=u order by id desc limit 10)t;
elsif op=2 then update products set stock=stock-1 where id=sku and stock>0; if not found then raise exception 'stock';end if;
insert into orders(buyer,product) values(u,sku) returning to_jsonb(id) into result;
end if;
return result;end $$;
revoke all on function public.sbi_shop_example(int,int) from public,anon,service_role;
grant execute on function public.sbi_shop_example(int,int) to authenticated;
commit;
select count(*) from sbi_shop_example.orders;

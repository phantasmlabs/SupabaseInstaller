"""Generate the shared catalog contract for the installer shop fixture only."""
import re
from shop_order import optimize_fixture

def catalog_fixture(sql):
    sql = optimize_fixture(sql)
    schema, = re.findall(r"create schema (sbi_shop_[a-z0-9]+);",sql)
    # The seed has consecutive IDs 1..50000 and category = id % 100.
    # A structural change disables the arithmetic mapping for the whole run.
    before = f"create function public.{schema}("
    if sql.count(before)!=1 or sql.count("if op=0 then")!=1:
        raise ValueError("Invalid catalog RPC")
    ddl = f"""
do $$ begin
 if (select count(*) from {schema}.products) <> 50000 or exists(
   select from {schema}.products where id not between 1 and 50000 or category is distinct from id%100)
 then raise exception 'Unexpected catalog layout'; end if;
end $$;
create table {schema}.page_versions(page int primary key, version uuid not null) with (fillfactor=65);
insert into {schema}.page_versions select i,gen_random_uuid() from generate_series(-1,1999)i;
create function {schema}.invalidate() returns trigger language plpgsql
set search_path=pg_catalog,{schema} as $$
begin
 if tg_op='UPDATE' and new.id=old.id and new.category=old.category then
   if new.id<=40000 then
     update page_versions set version=gen_random_uuid()
       where page=(new.id%100)+100*((new.id-1)/2000);
   end if;
 else
   delete from page_versions where page=-1;
 end if;
 return null;
end $$;
create trigger catalog_change after insert or delete or update on {schema}.products
 for each row execute function {schema}.invalidate();
create trigger catalog_reset after truncate on {schema}.products
 for each statement execute function {schema}.invalidate();
create function {schema}.read_page(k int) returns jsonb language sql stable
set search_path=pg_catalog,{schema} as $$
 select jsonb_build_object('version',version::text,'rows',
   (select jsonb_agg(t order by id) from
     (select id,price,stock from products where category=k%100 order by id offset (k/100)*20 limit 20)t))
 from page_versions where page=k and exists(select from page_versions where page=-1)
$$;
revoke all on function {schema}.read_page(int),{schema}.invalidate() from public;
"""
    return sql.replace(before,ddl+before).replace("if op=0 then","""if op=3 then
 select to_jsonb(version::text) into result from page_versions
 where page=sku%2000 and exists(select from page_versions where page=-1);
 elsif op=0 then""")

if __name__=="__main__":
    import sys
    sys.stdout.write(catalog_fixture(sys.stdin.read()))

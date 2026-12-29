"""Shop P3. Derive a page version from its visible content without a write per sale."""
import re
from shop_order import optimize_fixture

_SEED = "select i,i%100,100+i%2000,1000 from generate_series(1,50000)i;"


_OFFSET = "where category=sku%100 order by id offset ((sku/100)%20)*20 limit 20"
# Both existence tests and row reads see the same statement snapshot. Once
# category membership changes, even nonpositive IDs must remain visible.
_SEEK = """where category=sku%100
 and id >= case when exists(select from page_versions) then ((sku/100)%20)*2000+1
                else '-2147483648'::int end
 order by id offset case when exists(select from page_versions) then 0
                         else ((sku/100)%20)*20 end limit 20"""


def catalog_fixture(sql, *, page_clock=False):
    sql = optimize_fixture(sql)
    schema, = re.findall(r"create schema (sbi_shop_[a-z0-9]+);", sql)
    before = f"create function public.{schema}("
    if sql.count(before) != 1 or sql.count("if op=0 then") != 1 or sql.count(_SEED) != 1:
        raise ValueError("Invalid catalog fixture")
    # Place each page near its peers. Neither price nor stock is indexed, so HOT
    # updates remain possible. Never apply this transformation to a live table.
    sql = sql.replace(_SEED, _SEED[:-1] + " order by i%100,i;")
    # Leave write space throughout the buyer index, not just the last leaf.
    # An ascending scan backwards returns the same newest ten orders. Build
    # after loading so fillfactor applies uniformly to every buyer range.
    index = f"create index on {schema}.orders(buyer,id desc);"
    analyze = f"analyze {schema}.orders;"
    if any(sql.count(part) != 1 for part in (index, analyze, _OFFSET)):
        raise ValueError("Unexpected order index or catalog paging")
    sql = sql.replace(index, "").replace(analyze,
        f"create index on {schema}.orders(buyer,id) with (fillfactor=75);\n" + analyze)
    marker = "select from page_versions"
    seek = _SEEK.replace(marker, marker+" where page=-1") if page_clock else _SEEK
    sql = sql.replace(_OFFSET, seek)
    ddl = f"""
do $$ begin
 if (select count(*) from {schema}.products) <> 50000 or exists(
   select from {schema}.products where id not between 1 and 50000 or category is distinct from id%100)
 then raise exception 'Unexpected catalog layout'; end if;
end $$;
"""
    if page_clock:
        return _clock_fixture(sql, schema, before, ddl)
    ddl += f"""
-- One marker for the initial ID layout. Only membership changes invalidate it.
create table {schema}.page_versions(valid boolean primary key check(valid));
insert into {schema}.page_versions values(true);
create function {schema}.invalidate() returns trigger language plpgsql
set search_path=pg_catalog,{schema} as $$
begin
 delete from page_versions;
 return null;
end $$;
create trigger catalog_change after insert or delete or update of id,category or truncate
 on {schema}.products for each statement execute function {schema}.invalidate();

-- k%100 selects a category. In each block of 2,000 consecutive IDs every
-- category has exactly 20 rows, including category 0 at the right boundary.
-- Nested integer arrays are unambiguous, including NULL and negative values.
-- Always use the same statement snapshot for the version and returned rows.
create function {schema}.read_page(k int) returns jsonb language sql stable
set search_path=pg_catalog,{schema} as $$
 select jsonb_build_object('version',array_agg(array[price,stock] order by id)::text,
                           'rows',jsonb_agg(t order by id))
 from (select id,price,stock from products where category=k%100
       and id>(k/100)*2000 and id<=(k/100+1)*2000) t
 having k between 0 and 1999 and count(*)=20 and exists(select from page_versions)
$$;
revoke all on function {schema}.read_page(int),{schema}.invalidate() from public;
"""
    return sql.replace(before, ddl+before).replace("if op=0 then", """if op=3 then
 select to_jsonb(array_agg(array[price,stock] order by id)::text) into result
 from products where category=sku%100 and id>((sku/100)%20)*2000
   and id<=((sku/100)%20+1)*2000
 having count(*)=20 and exists(select from page_versions);
 elsif op=0 then""")



def _clock_fixture(sql, schema, before, ddl):
    # Only the isolated seed's immutable ID layout permits arithmetic paging.
    # Invalidate on structural changes, even if the new layout looks similar.
    # Writes to one page serialize on one small row. The fresh token and the
    # stock change become visible atomically, including to a physical replica.
    ddl += f"""
create table {schema}.page_versions(page int primary key, version uuid not null)
 with (fillfactor=60);
insert into {schema}.page_versions select i,gen_random_uuid() from generate_series(-1,1999)i;
analyze {schema}.page_versions;
create function {schema}.invalidate() returns trigger language plpgsql
set search_path=pg_catalog,{schema} as $$
begin
 if tg_level='STATEMENT' then
   delete from page_versions where page=-1;
 else
   update page_versions set version=gen_random_uuid()
     where page=new.id%100+100*((new.id-1)/2000);
 end if;
 return null;
end $$;
create trigger catalog_change after insert or delete or update of id,category or truncate
 on {schema}.products for each statement execute function {schema}.invalidate();
create trigger catalog_stock after update of price,stock on {schema}.products
 for each row when (new.id between 1 and 40000 and
 (new.price is distinct from old.price or new.stock is distinct from old.stock))
 execute function {schema}.invalidate();

create function {schema}.read_page(k int) returns jsonb language sql stable
set search_path=pg_catalog,{schema} as $$
 select jsonb_build_object('version',version::text,'rows',
   (select jsonb_agg(t order by id) from (select id,price,stock from products
    where category=k%100 and id>(k/100)*2000 and id<=(k/100+1)*2000)t))
 from page_versions where page=k and k between 0 and 1999
 and exists(select from page_versions where page=-1)
$$;
revoke all on function {schema}.read_page(int),{schema}.invalidate() from public;
"""
    return sql.replace(before, ddl+before).replace("if op=0 then", """if op=3 then
 select to_jsonb(version::text) into result from page_versions
 where page=sku%2000 and exists(select from page_versions where page=-1);
 elsif op=0 then""")


if __name__ == "__main__":
    import argparse
    import sys
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--page-clock", action="store_true",
                        help="Maintain transactional page tokens for standby reads")
    sys.stdout.write(catalog_fixture(sys.stdin.read(), page_clock=parser.parse_args().page_clock))

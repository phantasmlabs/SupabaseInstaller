"""Shop fixture only. Keep one synchronous transaction per successful order.

Usage: python3 shop_order.py optimize < setup.sql > setup-hot.sql
       python3 shop_order.py waits < baseline-waits
"""
import argparse
import json
import re
import sys


# Use an unambiguous column name for the updated SKU. A concurrent buyer
# rechecks stock after locking. If the INSERT fails the decrement rolls back.
WRITE_SQL = """with sold as (
  update products set stock=stock-1 where id=sku and stock>0 returning id
)
insert into orders(buyer,product) select u,sold.id from sold
returning to_jsonb(orders.id) into result;
if not found then raise exception 'stock';end if;"""

_OLD = """update products set stock=stock-1 where id=sku and stock>0; if not found then raise exception 'stock';end if;
insert into orders(buyer,product) values(u,sku) returning to_jsonb(id) into result;"""


def optimize_fixture(sql):
    """Transform only the known installer benchmark, never rewrite a live table."""
    tables = re.findall(r"create table (sbi_shop_[a-z0-9_]+)\.products\(id int primary key,category int,price int,stock int\);", sql)
    if len(tables) != 1 or sql.count(_OLD) != 1:
        raise ValueError("Expected the original shop fixture and order branch exactly once")
    name = tables[0]
    if sql.count(f"create function public.{name}(op int, sku int)") != 1:
        raise ValueError("Unexpected RPC name")
    # Leave space for HOT updates at initial load. No rewrite or maintenance
    # lock is necessary, and no mutable stock field is added to an index.
    ddl = f"create table {name}.products(id int primary key,category int,price int,stock int)"
    return sql.replace(ddl + ";", ddl + " with (fillfactor=85);").replace(_OLD, WRITE_SQL)


def summarize(lines):
    """Active backend sample proportions, not per-request latency or WAL times."""
    samples = active = sync = wal = missing = 0
    for line in lines:
        row = json.loads(line)
        if isinstance(row, dict):
            pg = row.get("pg")
            if not pg:
                missing += 1
                continue
            row = [row["time"], *(pg[k] for k in
                   ("active","running","sync_wait","wal_wait","lock_wait","io_wait","sync_streams"))]
        if not isinstance(row, list) or len(row) != 8 or any(
                type(v) is not int or v < 0 for v in row[1:]) or sum(row[2:7]) > row[1]:
            raise ValueError("Invalid PostgreSQL observation")
        samples += 1
        active += row[1]
        sync += row[3]
        wal += row[4]
        missing += int(row[7] == 0)
    return dict(samples=samples, missingOrNoSync=missing, activeBackendSamples=active,
                syncRepSamples=sync, walWaitSamples=wal,
                syncRepPercent=round(sync * 100 / active, 2) if active else None,
                walWaitPercent=round(wal * 100 / active, 2) if active else None)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("optimize", "waits"))
    if parser.parse_args().action == "optimize":
        sys.stdout.write(optimize_fixture(sys.stdin.read()))
    else:
        print(json.dumps(summarize(sys.stdin)))

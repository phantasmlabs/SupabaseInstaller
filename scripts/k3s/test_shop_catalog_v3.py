"""Set SBI_ORDER_DOCKER=1 for the isolated PostgreSQL correctness and WAL comparison."""
import os
from pathlib import Path
import secrets
import subprocess
import time
import unittest

import shop_catalog
import shop_catalog_v3


def fixture(name):
    return Path(__file__).with_name("shop_fixture.sql").read_text().replace("sbi_shop_example", name)


class Catalog(unittest.TestCase):
    def test_unknown_seed_rejected(self):
        with self.assertRaises(ValueError):
            shop_catalog_v3.catalog_fixture(fixture("sbi_shop_new").replace("1,50000", "0,49999"))

    def test_exact_signature_of_old_indexes_and_paging(self):
        seed = fixture("sbi_shop_new")
        for text in ("buyer,id desc", "offset ((sku/100)%20)*20"):
            with self.assertRaises(ValueError):
                shop_catalog_v3.catalog_fixture(seed.replace(text, ""))

    def test_clock_opt_in(self):
        sql = fixture("sbi_shop_test")
        self.assertNotIn("catalog_stock", shop_catalog_v3.catalog_fixture(sql))
        transformed = shop_catalog_v3.catalog_fixture(sql, page_clock=True)
        self.assertIn("catalog_stock", transformed)
        self.assertEqual(transformed.count("exists(select from page_versions where page=-1)"), 4)
        self.assertNotIn("from products", transformed.split("if op=3 then")[1].split("elsif")[0])

    @unittest.skipUnless(os.getenv("SBI_ORDER_DOCKER") == "1", "local Docker only")
    def test_snapshot_and_wal(self):
        def docker(*args, data=None):
            return subprocess.check_output(["docker", *args], input=data, text=True, timeout=90,
                    env=dict(os.environ, POSTGRES_PASSWORD=secrets.token_hex(32))).strip()
        cid = docker("run", "-d", "--pull=never", "--network", "none", "--rm", "-e", "POSTGRES_PASSWORD", "postgres:16")
        self.addCleanup(docker, "rm", "-fv", cid)
        for _ in range(60):
            if docker("exec", cid, "sh", "-c", "pg_isready -h 127.0.0.1 || true").endswith("accepting connections"):
                break
            time.sleep(.25)

        def run(sql):
            return docker("exec", "-i", cid, "psql", "-XAtq", "-U", "postgres", "-v", "ON_ERROR_STOP=1", data=sql)
        run("create role anon; create role authenticated; create role service_role;")
        wal = []
        for name, build in (
            ("sbi_shop_old", shop_catalog.catalog_fixture),
            ("sbi_shop_new", shop_catalog_v3.catalog_fixture),
            ("sbi_shop_clock", lambda sql: shop_catalog_v3.catalog_fixture(sql, page_clock=True)),
        ):
            run(build(fixture(name)))
            def query(sql):
                return run(f"""set search_path={name},pg_catalog;
                set request.jwt.claims='{{"shop_user":1,"shop_run":"{name}"}}';\n""" + sql)
            self.assertEqual(query(f"""
            select count(*) from generate_series(1,2000) k
            where public.{name}(0,k) is distinct from (read_page(k%2000)->'rows')
               or public.{name}(3,k) is distinct from (read_page(k%2000)->'version');
            """), "0")
            query("checkpoint;")
            lsn = query("select pg_current_wal_insert_lsn();")
            docker("exec", "-i", cid, "sh", "-c", "cat >/tmp/orders.sql", data=f"""
            set request.jwt.claims='{{"shop_user":1,"shop_run":"{name}"}}';
            select public.{name}(2, 1+((:client_id + 8 * :i) * 7919)%50000);
            \\set i :i + 1
            """)
            docker("exec",cid,"pgbench","-U","postgres","-n","-c","8","-j","4","-D","i=0",
                   "-t","1250","-f","/tmp/orders.sql","postgres")
            wal.append(int(query(f"select pg_wal_lsn_diff(pg_current_wal_insert_lsn(),'{lsn}');")))
            self.assertEqual(query("""select count(*) from products p left join
            (select product,count(*) n from orders where id>100000 group by product) t
            on t.product=p.id where stock<>1000-coalesce(n,0);
            select count(*) from orders where id>100000;
            show synchronous_commit;show fsync;show full_page_writes;"""),"0\n10000\non\non\non")
        print("10k order WAL bytes P2/P3/clock",wal)
        for name in ("sbi_shop_new", "sbi_shop_clock"):
            self.assertEqual(query(f"""
                select public.{name}(1,1) = (select jsonb_agg(t) from
                  (select id,buyer,product from orders where buyer=1 order by id desc limit 10)t);
                begin;
                insert into products values(-2147483648,1,-42,3);
                delete from products where id=201;
                select count(*) from generate_series(1,2000) k where
                  public.{name}(0,k) is distinct from (select jsonb_agg(t) from
                    (select id,price,stock from products where category=k%100
                     order by id offset ((k/100)%20)*20 limit 20)t);
                rollback;
                """), "t\n0")
            self.assertEqual(query(f"""
                create temp table cache as select k,read_page(k) prev from generate_series(0,1999)k;
                begin;
                update products set stock=stock-1 where id in (1,100,2000,2001,40000,40001);
                update products set price=null where id=2;
                select array_agg(k order by k) from cache where prev->'version'<>public.{name}(3,k+2000);
                select count(*) from cache where prev->'version'=public.{name}(3,k+2000)
                  and prev->'rows'<>public.{name}(0,k+2000);
                rollback;
                select count(*) from cache where prev<>read_page(k);
                begin;
                delete from products where id=1;
                select read_page(1) is null and public.{name}(3,1) is null;
                rollback;
                truncate products;
                select read_page(1) is null and public.{name}(3,1) is null;
                """), "{0,1,2,101,1900}\n0\n0\nt\nt")

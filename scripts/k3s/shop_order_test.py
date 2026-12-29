"""python3 -B -m unittest shop_order_test (set SBI_ORDER_DOCKER=1 for PostgreSQL)."""
import json
import os
import secrets
import subprocess
import time
import unittest
from pathlib import Path
from shop_catalog import catalog_fixture

from shop_order import WRITE_SQL, _OLD, optimize_fixture, summarize


class Order(unittest.TestCase):
    def test_transform_once(self):
        fixture = """create table sbi_shop_demo.products(id int primary key,category int,price int,stock int);
create function public.sbi_shop_demo(op int, sku int)""" + _OLD
        new = optimize_fixture(fixture)
        self.assertIn("fillfactor=85", new)
        self.assertIn(WRITE_SQL, new)
        for invalid in (fixture+fixture, new, fixture.replace("public.", "private.")):
            with self.assertRaises(ValueError):
                optimize_fixture(invalid)

    def test_wait_occupancy(self):
        for n in range(32):
            for waits in range(n+1):
                a = summarize([json.dumps([10,n,n-waits,waits,0,0,0,1]),'{"errors":["pg"]}'])
                self.assertEqual(a["syncRepPercent"],round(100*waits/n,2) if n else None)
                self.assertEqual(a["missingOrNoSync"],1)
        with self.assertRaises(ValueError):
            summarize(["[10,1,0,2,0,0,0,1]"])

    @unittest.skipUnless(os.getenv("SBI_ORDER_DOCKER")=="1","local Docker only")
    def test_stock_and_abort(self):
        def docker(*args, data=None):
            return subprocess.check_output(["docker",*args],input=data,text=True,timeout=45,
                                           env=dict(os.environ,POSTGRES_PASSWORD=secrets.token_hex(32))).strip()
        cid = docker("run","-d","--pull=never","--network","none","--rm","-e","POSTGRES_PASSWORD","postgres:16")
        try:
            for _ in range(50):
                if docker("exec",cid,"sh","-c","pg_isready -h 127.0.0.1 || true").endswith("accepting connections"):
                    break
                time.sleep(.25)

            def query(sql):
                return docker("exec","-i",cid,"psql","-XAtq","-U","postgres","-v","ON_ERROR_STOP=1",data=sql)

            query("""create table products(id int primary key, stock int) with (fillfactor=85);
            create table orders(id bigint generated always as identity primary key,buyer int check(buyer>=0),product int);
            insert into products select i, i-1 from generate_series(1,12)i;
            create function purchase(u int,sku int) returns jsonb language plpgsql as $$
            declare result jsonb;
            begin """ + WRITE_SQL + """
            return result; end $$;
            do $$begin
                perform purchase(-1,12);
                raise exception 'expected constraint failure';
            exception when check_violation then null; end$$;
            """)
            self.assertEqual(query("select stock from products where id=12;"),"11")
            # Exercise the real SQL under contention. Only expected sold-out
            # errors are caught. Every successful order is checked afterwards.
            docker("exec","-i",cid,"sh","-c","cat >/tmp/orders.sql",data="""
            DO $$begin
                for j in 1..12 loop
                    begin
                        perform purchase(1,j);
                    exception when raise_exception then
                        if sqlerrm <> 'stock' then raise; end if;
                    end;
                end loop;
            end$$;
            """)
            docker("exec",cid,"pgbench","-U","postgres","-n","-c","16","-j","4","-t","1","-f","/tmp/orders.sql","postgres")
            self.assertEqual(query("""select count(*) from products p where p.stock<>0
              or (select count(*) from orders where product=p.id)<>p.id-1;"""), "0")
            self.assertEqual(query("select count(*) from orders;"),"66")
            query("create role anon;create role authenticated;create role service_role;")
            query(catalog_fixture(Path(__file__).with_name("shop_fixture.sql").read_text()))
            # Every page, including category zero, must agree with the direct RPC.
            self.assertEqual(query("""
              set request.jwt.claims='{"shop_user":1,"shop_run":"sbi_shop_example"}';
              select count(*) from generate_series(1,2000) k
              where public.sbi_shop_example(0,k) is distinct from
                (sbi_shop_example.read_page(k%2000)->'rows');
              set search_path=sbi_shop_example,pg_catalog;
              create temp table previous as select * from page_versions;
              update products set stock=stock-1 where id in (1,100,2000,2001,40000,40001);
              select array_agg(p.page order by p.page) from page_versions p join previous b using(page)
                where p.version<>b.version;
              begin;
              delete from products where id=1;
              select read_page(1) is null;
              rollback;
              select read_page(1) is not null;
              truncate products;
              select read_page(1) is null;
            """),"0\n{0,1,101,1900}\nt\nt\nt")
            self.assertEqual(query("show synchronous_commit;show fsync;show full_page_writes;"),"on\non\non")
        finally:
            docker("rm","-fv",cid)

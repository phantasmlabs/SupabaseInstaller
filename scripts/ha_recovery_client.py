"""Runs only inside the isolated Linux client created by ha_recovery_smoke.py."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import sys
from types import SimpleNamespace

import psycopg2

root = Path("/lab")
spec = importlib.util.spec_from_file_location("cluster",Path(__file__).with_name("ha-region-cluster.py"))
cluster = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cluster)


def run():
    os.umask(0o077)
    os.chdir(root)
    cfg = json.loads((root/"s3.json").read_text())
    store = cluster.storage.S3(cfg)
    store.client.create_bucket(Bucket=store.bucket)
    opts = SimpleNamespace(project_id="shop",system_id=sys.argv[2],bundle=root/"bundle",
        target=root/"isolated",target_isolated=True,bin_dir=Path("/nix/var/nix/profiles/default/bin"),
        service_file=root/"stream",service="stream",writers_drained=True)
    key = "orders/invoice.bin/v1"
    body = bytes(range(256))*1024
    info = cluster.storage.describe(body,{"content-type":"application/octet-stream"})
    if sys.argv[1]=="pack":
        store.write(key,body,info,None)
        with psycopg2.connect(service="catalog") as conn, conn.cursor() as cur:
            cur.execute("SELECT system_identifier::text,pg_is_in_recovery(),current_setting('sbi.ha_jwt_v1') "
                        "FROM pg_control_system()")
            assert conn.info.ssl_in_use and cur.fetchone()==(opts.system_id,False,(root/"marker").read_text())
            cur.execute("CREATE TABLE storage.buckets(id text PRIMARY KEY); "
                        "CREATE TABLE storage.objects(bucket_id text REFERENCES storage.buckets,name text,"
                        "version text,metadata jsonb,PRIMARY KEY(bucket_id,name)); "
                        "INSERT INTO storage.buckets VALUES('orders'); "
                        "CREATE TABLE public.orders(id integer PRIMARY KEY, owner_id text); "
                        "INSERT INTO public.orders VALUES(1,'alpha'),(2,'beta'); "
                        "ALTER TABLE public.orders ENABLE ROW LEVEL SECURITY; "
                        "GRANT SELECT ON public.orders TO anon; "
                        "CREATE POLICY own ON public.orders FOR SELECT TO anon USING(owner_id=current_setting('lab.owner'))")
            cur.execute("INSERT INTO storage.objects VALUES('orders','invoice.bin','v1',%s)",
                        (json.dumps(dict(size=len(body),eTag=info["md5"],mimetype="application/octet-stream")),))
        conn.close()
        print(json.dumps(cluster.pack(opts,cfg)))
    else:
        opts.manifest_sha256 = sys.argv[3]
        try:
            cluster.restore(SimpleNamespace(**dict(vars(opts),system_id="1")),cfg)
        except ValueError as e:
            assert str(e)=="recovery identity mismatch" and not opts.target.exists() and not list(store.keys())
        else:
            raise AssertionError("foreign database accepted")
        receipt = cluster.restore(opts,cfg)
        assert store.read(key)==(body,info) and receipt["objects"]==1
        print(json.dumps(receipt))


if __name__=="__main__":
    run()

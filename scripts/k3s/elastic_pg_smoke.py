"""Opt-in isolated Docker K3s test for the first-boot PostgreSQL deployment."""
import base64
import hmac
import time
import argparse
import json
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import compute
import elastic_host
import elastic_pg as pg
import p8_control as control
import p8_upgrade as lab


def services(cid):
    for role, path, key in (("auth", "/settings", "anon"), ("storage", "/bucket", "service"),
                            ("realtime", "/api/tenants/realtime-dev/health", "anon")):
        address = lab.kubectl("get", "svc/shop-"+role, "-o", "jsonpath={.spec.clusterIP}")
        token = base64.b64decode(lab.kubectl("get", "secret/shop-pg-keys", "-o", "jsonpath={.data."+key+"}"))
        url = f"http://{address}:{pg.elastic_services.PORTS[role]}{path}"
        for attempt in range(15):
            try:
                result = json.loads(lab.docker("exec", "-i", cid, "sh", "-ec",
                    'read -r token; wget -T 5 -qO- --header="Authorization: Bearer $token" "$1"',
                    "probe", url, data=token+b"\n"))
                if (role == "auth" and result.get("disable_signup") is True or
                    role == "storage" and result == [] or
                    role == "realtime" and result.get("data", {}).get("healthy") is True):
                    break
            except (RuntimeError, ValueError):
                pass
            time.sleep(2)
        else:
            raise RuntimeError(role+" probe failed")
        print(role+" passed", flush=True)


def exercise(root, cid):
    call = compute.release.kubectl("/p8up", "p8up")
    lab.kubectl("create", "namespace", "p8up")
    args = argparse.Namespace(name="shop", secret="app", namespace="p8up", project_origin="https://app.example.test", init_supabase="--supabase" in sys.argv)
    record = dict(operation=secrets.token_hex(16))
    def prepare(path, owner):
        lab.docker("exec", cid, "sh", "-ec",
                   'mkdir -p "$1"; echo "$2" >"$1/owner"; touch "$1/first"; chown -R 100:101 "$1"; chmod 700 "$1"',
                   "prepare", str(path), owner)
    with checkpoint.locked(root/"state") as journal:
        for attempt in range(2):
            pg.install(call, args, record, journal, compute.nodes.discover(call)[0], elastic_host.create, prepare)
            def sql(query):
                return lab.kubectl("exec", "deployment/shop-pg", "-c", "postgres", "--", "psql", "-XAtq", "-h", "/tmp",
                                   "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-c", query)
            if not attempt:
                sql("CREATE TABLE orders(id int primary key); INSERT INTO orders VALUES (42); GRANT SELECT ON orders TO anon")
                lab.kubectl("rollout", "restart", "deployment/shop-pg")
                lab.kubectl("rollout", "status", "deployment/shop-pg", "--timeout=120s")
        lab.require(sql("SELECT id FROM orders") == "42", "restart lost data")
        if args.init_supabase:
            lab.require(sql("SELECT count(*) FROM pg_namespace WHERE nspname IN ('auth','storage','_realtime','supabase_functions')") == "4", "missing project schemas")
            lab.require(sql("SELECT count(*) FROM pg_database WHERE datname='_supabase'") == "1", "missing internal DB")
        source = root/"functions"/"quote"
        source.mkdir(parents=True)
        (source/"index.ts").write_text('Deno.serve(() => new Response("v1"))')
        manifest = compute.workloads.render("p8up", "shop", "app", source.parent, pool=4)
        compute.release.publish(manifest, "app", call)
        if args.init_supabase:
            services(cid)
        address = lab.kubectl("get", "svc/shop-rest", "-o", "jsonpath={.spec.clusterIP}")
        response = lab.docker("exec", cid, "wget", "-qO-", "http://"+address+":3000/orders")
        lab.require(json.loads(response) == [{"id":42}], "database query failed")
        key = base64.b64decode(lab.kubectl("get", "secret/app", "-o", "jsonpath={.data.PGRST_JWT_SECRET}"))
        def enc(data):
            return base64.urlsafe_b64encode(data).rstrip(b"=")
        body = enc(b'{"alg":"HS256","typ":"JWT"}') + b"." + enc(json.dumps(
            dict(role="anon", iss="supabase-manager", exp=int(time.time())+300)).encode())
        token = body+b"."+enc(hmac.digest(key, body, "sha256"))
        sql("CREATE VIEW quote AS SELECT 1 AS id,3897 AS total; GRANT SELECT ON quote TO anon; NOTIFY pgrst, 'reload schema'")
        time.sleep(2)
        lab.probe(token, "v1", 3)
        print("PostgreSQL init, restart, repeat install, TLS REST and JWT Functions passed")


def main():
    with tempfile.TemporaryDirectory() as temp:
        root = Path(temp)
        lab.configure(root)
        network = lab.docker("network", "create", "--internal", "p8up-net")
        cid = None
        try:
            gw = lab.docker("network", "inspect", "-f", "{{(index .IPAM.Config 0).Gateway}}", network)
            cid = lab.docker("run", "-d", "--network", "p8up-net", "--name", "p8up-k3s", "--privileged",
                             "--tmpfs", "/run", "--tmpfs", "/var/run", "--entrypoint", "/bin/sh", lab.K3S,
                             "-ec", 'ip route add default via "$1"; exec /bin/k3s server --disable=traefik,servicelb,metrics-server,local-storage --disable-network-policy --node-name p8up-k3s', "boot", gw)
            archive = root/"images.tar"
            lab.docker("save", "-o", str(archive), pg.IMAGE, *lab.IMAGES[:4], *(pg.elastic_services.IMAGES.values() if "--supabase" in sys.argv else []))
            control.wait(lambda: control.runtime_ready(cid))
            with archive.open("rb") as f:
                subprocess.run(["docker", "exec", "-i", cid, "ctr", "images", "import", "-"],
                               stdin=f, stdout=subprocess.DEVNULL, check=True, timeout=240)
            lab.kubectl("wait", "node/p8up-k3s", "--for=condition=Ready", "--timeout=90s")
            exercise(root, cid)
        finally:
            if cid:
                lab.docker("rm", "-fv", cid)
            lab.docker("network", "rm", network)


if __name__ == "__main__":
    main()

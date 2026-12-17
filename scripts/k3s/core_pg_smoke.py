"""Single-host Docker exercise of physical replication on three real K3s servers."""
import argparse
import base64
import json
from pathlib import Path
from unittest.mock import patch
import secrets
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import compute
import elastic_host
import elastic_pg as pg
import elastic_services
import p8_control as lab
import p8_upgrade as dockerlab


def exercise(root, supabase):
    apps = "--shared-apps" in sys.argv
    if apps and not (supabase and "--failover" in sys.argv):
        raise ValueError("--shared-apps requires --supabase --failover")
    joint = "--social" in sys.argv
    if joint:
        if not apps:
            raise ValueError("--social requires --shared-apps")
        import core_social_smoke
        core_social_smoke.build(root)
    archive = root/"images.tar"
    lab.docker("save", "-o", str(archive), lab.BOX, "rancher/mirrored-pause:3.6", pg.IMAGE,
               *(elastic_services.IMAGES.values() if supabase else []), *([elastic_services.SOCIAL_AUTH] if apps else []))
    def membership(kub, size):
        if size != 3:
            return
        import core_pg as ha
        kub("create", "ns", "lab")
        host = kub("get", "nodes", "-o", "jsonpath={.items[0].metadata.name}")
        if "--partition" in sys.argv:
            # In this fixture K3s is PID 1. Its leader-election exit would also
            # kill PostgreSQL and invalidate the live isolated-writer scenario.
            leases = json.loads(kub("get","leases","-n","kube-system","-o","json"))["items"]
            holders = [l["spec"].get("holderIdentity","") for l in leases]
            names = sorted(n["metadata"]["name"] for n in json.loads(kub("get","nodes","-o","json"))["items"])
            host = next(n for n in reversed(names) if not any(n in h for h in holders))
        access = host
        def call(*args, body=None):
            if apps and args[0]=="create" and body:
                obj = json.loads(body)
                if obj.get("kind")=="Deployment":
                    # This isolated drill runs without CoreDNS. Supply only a documentation address.
                    obj["spec"]["template"]["spec"]["hostAliases"]=[dict(ip="192.0.2.10",hostnames=["login.example.com"])]
                    if joint:
                        social.auth(obj["spec"]["template"]["spec"])
                    body = json.dumps(obj).encode()
            return dockerlab.docker("exec", "-i", access, "kubectl", "-n", "lab", *args, data=body).encode()
        def prepare(path, owner):
            dockerlab.docker("exec", host, "sh", "-ec",
                'mkdir -p "$1"; echo "$2" >"$1/owner"; touch "$1/first"; chown -R 100:101 "$1"; chmod 700 "$1"',
                "prepare", str(path), owner)
        args = argparse.Namespace(name="shop", secret="app", namespace="lab", project_origin="https://app.example.test",
                                  init_supabase=supabase)
        uid = kub("get", "ns", "kube-system", "-o", "jsonpath={.metadata.uid}")
        nodes = sorted(compute.nodes.discover(call),key=lambda n:n["name"]!=host)
        cfg = compute.initial_policy(uid, nodes[:1])
        record = dict(operation=secrets.token_hex(16), cluster=uid, name="shop", namespace="lab")
        record["project"] = args.project_origin
        if apps:
            import core_apps_smoke as checks
            args.s3_files = root/"inputs"
            args.social_site_origin = "https://site.example.test"
            args.manual_linking = True
        if joint:
            args.allow_signup = True
            social = core_social_smoke.Social(root,call,nodes,record)
        with checkpoint.locked(root/"host") as journal, checkpoint.locked(root/"pool") as state:
            pool = compute.Pool(call, state, cfg, "lab", "shop")
            pool.pause(True, time.time())
            pool.bind_cores([{k:n[k] for k in ("name","uid","ip")} for n in nodes[1:]], time.time())
            boot = "SUPABASE_BOOT" if supabase else "BOOT"
            # Test-only persistent startup failure, after a real postmaster shutdown.
            fault = "test ! -e /store/boot-fault\n" if "--boot-fault" in sys.argv else ""
            with patch.object(pg, boot, fault+getattr(pg, boot)):
                pg.install(call, args, record, journal, nodes[0], elastic_host.create, prepare)
            sql = lambda query, name="shop-pg": ha.sql(call, name, "postgres", query)
            sql("CREATE TABLE orders(id int primary key); INSERT INTO orders VALUES (42)")
            print("primary ready", flush=True)
            try:
                ha.install(pool, record, journal, True)
                if "--failover" in sys.argv:
                    import core_failover as failover
                    partition = "--partition" in sys.argv
                    network = host.rsplit("-",1)[0]
                    detach = "--detach" in sys.argv
                    def isolate(action):
                        for chain,direction in (("PREROUTING","-i"),("OUTPUT","-o")):
                            lab.docker("exec",host,"iptables","-t","raw",action,chain,direction,"eth0","-j","DROP")
                    def disconnected():
                        if detach:
                            return not json.loads(lab.docker("inspect","-f","{{json .NetworkSettings.Networks}}",host))
                        isolate("-C")
                        return True
                    def transport(node, args, body):
                        compute.require(node["name"]==host,"wrong management target")
                        return dockerlab.docker("exec","-i",host,"sh","-s","--",*args,data=body).encode()
                    driver = transport if partition else None
                    def tick():
                        controller = failover.Controller(call,journal.read(),journal,driver)
                        phase = controller.tick()
                        print(phase,flush=True)
                        return controller.s
                    if joint:
                        social.start()
                    if apps:
                        session = checks.verify(call,"shop-pg",None,social.target(False) if joint else None)
                    if joint:
                        social.restart_manager()
                    compute.require(tick()["armed"],"not armed")
                    sql("GRANT SELECT,INSERT ON orders TO authenticator; INSERT INTO orders VALUES (43)")
                    if partition:
                        if detach:
                            lab.docker("network","disconnect",network,host)
                        else:
                            isolate("-I")
                        print("primary network disconnected",flush=True)
                        def client(target):
                            def request(*args,body=None):
                                return dockerlab.docker("exec","-i",target,"kubectl","-n","lab",*args,data=body,timeout=15).encode()
                            return request
                        def switch():
                            nonlocal access
                            endpoints = {client(n["name"]):n["name"] for n in nodes}
                            try:
                                access = endpoints[failover.available_api(endpoints, uid)]
                                return access != host
                            except (ValueError,RuntimeError):
                                return False
                        lab.wait(switch,seconds=90)
                        print("using surviving API",access,flush=True)
                        def offline():
                            try:
                                return not next(n["ready"] for n in compute.nodes.discover(call) if n["name"]==host)
                            except RuntimeError:
                                return False
                        lab.wait(offline,seconds=140)
                        compute.require(disconnected(),
                                        "primary still connected")
                        cid = journal.read()["database"]["failover"]["armed"]["container"]
                        compute.require(lab.docker("exec",host,"crictl","ps","--no-trunc","--id",cid,"-q")==cid,
                                        "primary exited before independent retirement")
                        print("isolated primary container still running",flush=True)
                    elif "--boot-fault" in sys.argv:
                        try:
                            call("exec","deployment/shop-pg","-c","postgres","--","sh","-ec",
                                 "touch /store/boot-fault; pg_ctl -D /store/data -m fast -w stop")
                        except RuntimeError:
                            pass  # Container exit can close the exec connection.
                        def crashed():
                            pods = json.loads(call("get","pods","-l","sbi-elastic-pg="+record["operation"],"-o","json"))
                            status = pods["items"][0]["status"]
                            containers = status.get("containerStatuses",[])+status.get("initContainerStatuses",[])
                            return (any(c["name"]=="postgres" and not c["ready"] and c["restartCount"]>0 for c in containers)
                                    and not json.loads(call("get","deployment/shop-pg","-o","json"))["status"].get("availableReplicas"))
                        lab.wait(crashed,seconds=60)
                        print("postmaster stopped, restart failed",flush=True)
                    else:
                        call("scale","deployment/shop-pg","--replicas=0")
                    lost = False
                    for _ in range(15):
                        if not lost and journal.read()["database"]["failover"]["phase"]=="promote":
                            def lose_ack(*args,body=None):
                                response = call(*args,body=body)
                                if body and b"SELECT pg_promote(" in body:
                                    raise TimeoutError("promotion response lost")
                                return response
                            try:
                                failover.Controller(lose_ack,journal.read(),journal,driver).tick()
                            except TimeoutError:
                                lost = True
                                print("lost promotion reply",flush=True)
                        current = tick()
                        if current["phase"]=="returning":
                            break
                        if current["generation"] == 1:
                            break
                        time.sleep(2)
                    compute.require(lost and (current["phase"]=="returning" if partition else current["generation"]==1),
                                    "takeover not complete")
                    writer = current["primary"] if not partition else "shop-pg-g1"
                    service = json.loads(call("get","service/shop-pg","-o","json"))
                    creds = json.loads(call("get","secret/app","-o","json"))
                    uri = base64.b64decode(creds["data"]["PGRST_DB_URI"]).decode()
                    password = uri.split(":",2)[2].split("@")[0]
                    address = service["spec"]["clusterIP"]
                    def probe():
                        try:
                            return call("exec","-i","deployment/"+writer,"-c","postgres","--","sh","-ec",
                                'read -r PGPASSWORD; export PGPASSWORD; export PGHOSTADDR="$1" PGSSLMODE=verify-full '
                                'PGSSLROOTCERT=/keys/server.crt PGCONNECT_TIMEOUT=3; '
                                'exec psql -XAtq -h shop-pg.lab.svc.cluster.local -U authenticator -d postgres '
                                '-v ON_ERROR_STOP=1 -c "INSERT INTO orders VALUES (44) ON CONFLICT DO NOTHING; SELECT count(*) FROM orders"',
                                "probe",address,body=password.encode()+b"\n")==b"3"
                        except RuntimeError:
                            return False
                    lab.wait(probe,seconds=30)
                    print("original TLS writer service verified",flush=True)
                    if apps:
                        checks.verify(call,writer,session,social.target(True) if joint else None)
                    if partition:
                        compute.require(disconnected(),
                                        "write not made during partition")
                        if detach:
                            lab.docker("network","connect","--ip",nodes[0]["ip"],network,host)
                            lab.docker("exec",host,"sh","-ec",'ip route replace default via "$1"', "route",
                                       lab.docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",network))
                        else:
                            isolate("-D")
                        lab.wait(lambda:next(n["ready"] for n in compute.nodes.discover(call) if n["name"]==host))
                        for _ in range(5):
                            current = tick()
                            if current["generation"]==1:
                                break
                    compute.require(current["generation"]==1 and tick()["armed"],"takeover not rearmed")
                    compute.require(current["followers"][1]["name"]==host,"old primary did not return")
                    for suffix in ("","-b","-c"):
                        lab.wait(lambda: sql("SELECT string_agg(id::text,',' ORDER BY id) FROM orders",
                                             current["primary"]+suffix)=="42,43,44",seconds=30)
                    print("automatic takeover and old primary host rejoin passed",flush=True)
                    return
                sql("INSERT INTO orders VALUES (43)")
                for name in ("shop-pg-b", "shop-pg-c"):
                    lab.wait(lambda: sql("SELECT count(*) FROM orders", name) == "2", seconds=30)
                call("scale","deployment/shop-pg-b","--replicas=0")
                lab.wait(lambda: sql("SELECT count(*) FROM pg_stat_replication WHERE sync_state='quorum'")=="1")
                sql("INSERT INTO orders VALUES (45)")
                lab.wait(lambda: sql("SELECT count(*) FROM orders","shop-pg-c")=="3")
                print("one standby offline, sync commit verified", flush=True)
                call("scale","deployment/shop-pg-b","--replicas=1")
                call("rollout","status","deployment/shop-pg-b","--timeout=120s")
                ha.install(pool, record, journal, True)
                sql("INSERT INTO orders VALUES (44)")
                for name in ("shop-pg-b", "shop-pg-c"):
                    lab.wait(lambda: sql("SELECT count(*) FROM orders", name) == "4", seconds=30)
                print("replication, restart and repeat installation passed", flush=True)
            except Exception:
                print(kub("get", "pods", "-n", "lab", "-o", "wide",node=access))
                for name in ("shop-pg-b", "shop-pg-c"):
                    try:
                        logs = kub("logs", "-n", "lab", "deployment/"+name, "-c", "postgres","--tail=10",node=access)
                        for line in logs.splitlines():
                            if not any(x in line.lower() for x in ("password","secret","token","key","conninfo")):
                                print(line[:160])
                    except Exception:
                        pass
                raise
    def run(kub,size):
        if apps and size==3:
            import core_apps_smoke as checks
            host = kub("get","nodes","-o","jsonpath={.items[0].metadata.name}")
            with checks.minio(root,host.rsplit("-",1)[0]):
                membership(kub,size)
        else:
            membership(kub,size)
    lab.drill(3, archive, membership=run)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        exercise(Path(tmp), "--supabase" in sys.argv)

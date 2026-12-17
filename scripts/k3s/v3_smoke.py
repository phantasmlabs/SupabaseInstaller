"""Opt-in V3 integration on an internal Docker network, without cloud or host kubeconfig."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
import checkpoint
import core_apps_smoke as checks
import core_pg
import elastic_pg
import elastic_services
import p8_control as lab
import p8_upgrade
import v3
import v3_pool
import v3_metrics
import workloads

def run(ha_verify=None,*,readers=0,evolving=False,recovery=False):
    prefix="sbi-v3-"+secrets.token_hex(4)
    db,app=prefix+"-db",prefix+"-app"
    server=app if ha_verify and not evolving else db
    peers=[prefix+"-b",prefix+"-c"] if ha_verify else []
    extra=[prefix+"-r"+str(i+1) for i in range(readers)]
    if recovery:
        extra.append(prefix+"-restore")
    with ExitStack() as stack:
        root=Path(stack.enter_context(tempfile.TemporaryDirectory()))
        certs=Path(stack.enter_context(tempfile.TemporaryDirectory(dir="/private/tmp" if sys.platform=="darwin" else None)))
        network=lab.docker("network","create","--internal",prefix)
        stack.callback(lab.docker,"network","rm",network)
        gateway=lab.docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",network)
        stack.enter_context(checks.minio(certs,prefix))
        def launch(node,images):
            opts=["server","--disable=traefik,servicelb,metrics-server,local-storage,coredns","--disable-network-policy"]
            script='ip route add default via "$1"; shift; '
            if node!=server:
                addr=lab.docker("inspect","-f","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",server)
                opts=["agent","--server","https://"+addr+":6443","--token-file","/run/token"]
                script+='until test -s /run/token; do sleep .1; done; '
            cid=lab.docker("run","-d","--pull=never","--network",network,"--name",node,"--hostname",node,
                "--privileged","--cpus","2","--memory","4g","--memory-swap","4g","--tmpfs","/run","--tmpfs","/var/run",
                "--entrypoint","sh","rancher/k3s:"+lab.OLD,"-ec",script+'exec k3s "$@"',"boot",gateway,*opts,"--node-name",node)
            stack.callback(lab.docker,"rm","-fv",cid)
            if node!=server:
                token=lab.docker("exec",server,"cat","/var/lib/rancher/k3s/server/agent-token")
                p8_upgrade.docker("exec","-i",node,"sh","-ec","umask 077; cat >/run/key; mv /run/key /run/token",data=token.encode())
            lab.wait(lambda:lab.runtime_ready(cid))
            if evolving and node==db:
                with applications.result().open("rb") as f:
                    lab.docker("exec","-i",cid,"ctr","images","import","-",stdin=f,timeout=240)
            archive=images.result()
            with archive.open("rb") as f:
                lab.docker("exec","-i",cid,"ctr","images","import","-",stdin=f,timeout=240)
            print("loaded",node,flush=True)
        def call(*args,body=None,timeout=210):
            try:
                return p8_upgrade.docker("exec","-i",server,"kubectl","-n","lab",*args,data=body,timeout=timeout).encode()
            except (RuntimeError,subprocess.TimeoutExpired):
                raise RuntimeError("kubectl failed: "+" ".join(args[:3])) from None
        def registered():
            return lab.docker("exec",server,"test","-s","/var/lib/rancher/k3s/server/agent-token")==""
        def save_images(role,*images):
            archive=root/role
            lab.docker("save","-o",str(archive),"rancher/mirrored-pause:3.6",*images,timeout=300)
            return archive
        with ThreadPoolExecutor(4+len(peers)+len(extra)) as workers:
            database=workers.submit(save_images,"data",elastic_pg.IMAGE,v3_pool.IMAGE,v3_metrics.IMAGE,*([workloads.REST_IMAGE] if readers else []))
            applications=workers.submit(save_images,"apps",elastic_services.SOCIAL_AUTH,elastic_services.IMAGES["storage"],
                elastic_services.IMAGES["realtime"],workloads.REST_IMAGE,workloads.FUNCTIONS_IMAGE,v3_metrics.PROMETHEUS)
            tasks=[workers.submit(launch,server,applications if server==app else database)]
            lab.wait(registered)
            if not evolving:
                tasks.extend(workers.submit(launch,node,applications if node==app else database)
                         for node in [app,db,*peers,*extra] if node!=server)
            for task in tasks:
                task.result()
        call("create","namespace","lab")
        call("wait",*("node/"+n for n in ([db] if evolving else [db,app,*peers,*extra])),"--for=condition=Ready","--timeout=60s")
        uid=json.loads(call("get","namespace/kube-system","-o","json"))["metadata"]["uid"]
        args=argparse.Namespace(name="shop",namespace="lab",authorize_cluster=uid,database_node=db,application_node=app,
            s3_files=certs/"inputs",init_supabase=True,functions_dir=None,project_origin="https://app.example.test",
            social_site_origin="https://site.example.test",manual_linking=True,allow_signup=False)
        args.replica_node=peers
        if recovery:
            args.restore_node=extra[-1]
        if readers:
            args.reader_node=extra[:readers]
            args.read_policy=dict(upRps=3,downRps=1,upSamples=2,downSamples=3,cooldown=2,maxLagBytes=65536)
        with checkpoint.locked(certs/"journal") as journal:
            try:
                if evolving:
                    single=argparse.Namespace(**dict(vars(args),single=True,application_node=db,replica_node=[],reader_node=[],read_policy=None))
                    v3.install(call,single,journal,lab_aliases=True)
                    print("single node ready",flush=True)
                    def join():
                        with ThreadPoolExecutor(3+readers) as pool:
                            jobs=[pool.submit(launch,n,applications if n==app else database) for n in [app,*peers,*extra]]
                            for job in jobs:
                                job.result()
                        call("wait",*("node/"+n for n in [app,*peers,*extra]),"--for=condition=Ready","--timeout=60s")
                    return ha_verify(call,args,journal,join)
                v3.install(call,args,journal,lab_aliases=True)
                print("all deployments ready",flush=True)
                (ha_verify or verify)(call,args,journal)
            except Exception:
                print(call("get","pods","-o","wide").decode(),flush=True)
                raise


def verify(call,args,journal):
    sql=lambda q:core_pg.sql(call,"shop-pg","supabase_admin",q)
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    def endpoint(ref):
        return get("service/"+ref)["spec"]["clusterIP"]
    def web(url):
        return lab.docker("exec",args.application_node,"wget","-T","3","-qO-",url)
    prom="http://"+endpoint("shop-db-prom")+":9090/api/v1/query?query="
    def metric(key):
        rows=json.loads(web(prom+key))["data"]["result"]
        return float(rows[0]["value"][1]) if rows else -1
    def ready():
        return metric("sbi_pg_up")==metric("sbi_pool_up")==1
    lab.wait(ready,seconds=40)
    sql("CREATE TABLE orders(id int primary key); GRANT SELECT ON orders TO anon; INSERT INTO orders VALUES (1); NOTIFY pgrst,'reload schema'")
    # Explicit reload because transaction mode cannot retain a LISTEN session.
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    rest="http://"+endpoint("shop-rest")+":3000/orders?select=id"
    lab.wait(lambda:json.loads(web(rest))==[{"id":1}],seconds=45)
    assert web("http://"+endpoint("shop-functions")+":9000/health")=="ok"
    before=metric("sbi_pool_transactions_total")
    for _ in range(20):
        assert json.loads(web(rest))==[{"id":1}]
    lab.wait(lambda:metric("sbi_pool_transactions_total")>=before+20,seconds=40)
    print("pool transactions",before,metric("sbi_pool_transactions_total"),"backends",metric("sbi_pool_backends"),flush=True)
    session=checks.verify(call,"shop-storage",None)
    assert sql("SELECT EXISTS(SELECT FROM pg_stat_activity a JOIN pg_stat_ssl s USING(pid) WHERE a.usename='supabase_admin' AND a.client_addr IS NOT NULL AND s.ssl)")=="t"
    assert sql("SELECT count(*) FROM pg_stat_activity WHERE usename IN ('authenticator','supabase_auth_admin','supabase_storage_admin') AND client_addr <> '127.0.0.1'")=="0"
    pods=get("pods")["items"]
    for pod in pods:
        name=pod["metadata"]["name"]
        assert pod["spec"]["nodeName"]==(args.database_node if name.startswith("shop-pg-") else args.application_node)
    identity=sql("SELECT system_identifier,pg_postmaster_start_time() FROM pg_control_system()")
    call("delete","pod",next(p["metadata"]["name"] for p in pods if p["metadata"]["name"].startswith("shop-auth-")),"--timeout=60s")
    call("rollout","status","deployment/shop-auth","--timeout=90s")
    checks.verify(call,"shop-storage",session)
    assert sql("SELECT system_identifier,pg_postmaster_start_time() FROM pg_control_system()")==identity
    assert sql("SELECT count(*) FROM orders")=="1"
    v3.install(call,args,journal,lab_aliases=True)
    print("V3 passed: independent restart, durable data, monitored pool, idempotent install",flush=True)


if __name__=="__main__":
    run()

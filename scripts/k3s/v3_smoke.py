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
import threading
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

def run(ha_verify=None,*,readers=0,evolving=False,recovery=False,starter=False,worker_memory=None,mixed_mib=None,witness_mib=None,witness_cpus=2,version=lab.OLD,install_single=None,ssh_hosts=None,app_verify=None,extra_images=(),functions_dir=None,isolation=False,register_images=False,cpu_metrics=None,enable_dns=False,meter_worker=False,network_policy=False,after_evolution=None,meter_images=(),
        bind_images=False,register_postgres=False,extra_data_images=(),after_install=None,reader_cooldown=2,reader_policy=None):
    if after_evolution is not None and not evolving:
        raise ValueError("expected an evolving lab")
    if after_install is not None and (evolving or not ha_verify):
        raise ValueError("expected a native HA lab")
    prefix="sbi-v3-"+secrets.token_hex(4)
    db,app=prefix+"-db",prefix+"-app"
    server=app if ha_verify and not evolving else db
    peers=[prefix+"-b",prefix+"-c"] if ha_verify else []
    if mixed_mib is not None:
        assert starter and 1024 <= mixed_mib <= 4096
    if worker_memory:
        assert evolving and not starter and not recovery and not readers
    if starter:
        assert evolving and not readers
        peers=[prefix+"-b",prefix+"-w"]
    extra=[prefix+"-r"+str(i+1) for i in range(readers)]
    if meter_worker:
        assert ha_verify and not evolving and not starter and not recovery
        extra.append(prefix+"-meter")
    if meter_images:
        assert starter and mixed_mib and not recovery and not meter_worker and network_policy
        extra.extend([app,prefix+"-meter"])
    if recovery:
        extra.append(prefix+"-restore")
    with ExitStack() as stack:
        root=Path(stack.enter_context(tempfile.TemporaryDirectory()))
        certs=Path(stack.enter_context(tempfile.TemporaryDirectory(dir="/private/tmp" if sys.platform=="darwin" else None)))
        netargs = ["--subnet",f"10.198.{secrets.randbelow(250)}.0/24"] if ssh_hosts is not None else []
        network=lab.docker("network","create","--internal",*netargs,prefix)
        stack.callback(lab.docker,"network","rm",network)
        gateway=lab.docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",network)
        stack.enter_context(checks.minio(certs,prefix))
        guard=secrets.token_hex(16)
        server_ready=threading.Event()
        def launch(node,images):
            voter = starter and node not in extra
            opts=["server","--disable=traefik,servicelb,metrics-server,local-storage,coredns","--disable-network-policy"]
            if network_policy:
                opts.remove("--disable-network-policy")
            if enable_dns:
                opts[1]=opts[1].replace(",coredns","")
            if cpu_metrics:
                opts[1]=opts[1].replace("metrics-server,","")
            if isolation:
                opts=["server","--disable=traefik,servicelb,metrics-server,local-storage","--secrets-encryption"]
            script='ip route add default via "$1"; shift; '
            if starter and node==server:
                opts.append("--cluster-init")
            if node!=server:
                addr=lab.docker("inspect","-f","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",server)
                opts=(opts if voter else ["agent"])+["--server","https://"+addr+":6443","--token-file","/run/token"]
                if voter or worker_memory or meter_images and node in extra:
                    opts+=["--node-taint","supabase-manager.io/join="+guard+":NoSchedule"]
                if mixed_mib and node==peers[0]:
                    opts+=["--node-label","supabase-manager.io/compact-mixed=true",
                           "--kubelet-arg=kube-reserved=memory=320Mi","--kubelet-arg=system-reserved=memory=256Mi"]
                if starter and node==peers[1]:
                    opts+=["--disable-apiserver","--disable-controller-manager","--disable-scheduler"]
                script+='until test -s /run/token; do sleep .1; done; '
            limit=worker_memory if worker_memory and node==app else "4g"
            if mixed_mib and node == peers[0]:
                limit = f"{mixed_mib}m"
            if starter and witness_mib and node == peers[1]:
                limit = f"{witness_mib}m"
            env=[]
            if mixed_mib and node==peers[0]:
                env=["-e","GOGC=25","-e","GOMEMLIMIT=320MiB","-e","GOMAXPROCS=2","-e","GODEBUG=disablethp=1"]
            endpoint = (ssh_hosts or {}).get(node)
            net = ["--network",network,"--hostname",node]
            if endpoint:
                net.extend(["--ip", endpoint])
            # Empty host maps need the private subnet, not a bind mount of
            # multi-GB image archives. Stream those archives into containerd.
            if ssh_hosts or bind_images:
                net.extend(["-v",str(root.resolve())+":/lab-images:ro"])
            cid=lab.docker("run",*env,"-d","--pull=never",*net,"--name",node,
                "--privileged","--cpus",str(witness_cpus if starter and node==peers[1] else 2),"--memory",limit,"--memory-swap",limit,"--tmpfs","/run","--tmpfs","/var/run",
                "--entrypoint","sh","rancher/k3s:"+version,"-ec",script+'exec k3s "$@"',"boot",gateway,*opts,"--node-name",node)
            # Docker Desktop can take minutes to reclaim a K3s image store
            # under disk pressure. Keep cleanup scoped to this exact lab ID.
            stack.callback(lab.docker,"rm","-fv",cid,timeout=600)
            if node!=server:
                token=lab.docker("exec",server,"cat","/var/lib/rancher/k3s/server/"+("token" if voter else "agent-token"))
                p8_upgrade.docker("exec","-i",node,"sh","-ec","umask 077; cat >/run/key; mv /run/key /run/token",data=token.encode())
            lab.wait(lambda:lab.runtime_ready(cid))
            if node==server:
                server_ready.set()
            if mixed_mib and node==peers[0]:
                lab.docker("exec","-d",cid,"sh","-ec", """
cd /sys/fs/cgroup
while true; do
  awk -v used="$(cat memory.current)" '$1=="inactive_file" {print int((used-$2)/1048576)}' memory.stat >>/run/working-set
  sleep 0.5
done
""")
            def load(archive):
                # Parallel K3s imports compete for a single Docker VM's disk.
                # This limit applies only to offline image preparation.
                import_timeout=600
                print("importing",node,archive.name,flush=True)
                if ssh_hosts or bind_images:
                    try:
                        lab.docker("exec",cid,"ctr","images","import","/lab-images/"+archive.name,timeout=import_timeout)
                        return
                    except subprocess.CalledProcessError as exc:
                        # A shared Desktop mount can lose a read while unpacking.
                        # Repeat only the idempotent import of the same offline archive.
                        print("mounted import failed",node,archive.name,exc.stderr[-250:].decode(errors="replace"),
                              "retrying via stdin",flush=True)
                with archive.open("rb") as f:
                    lab.docker("exec","-i",cid,"ctr","images","import","-",stdin=f,timeout=import_timeout)
            if evolving and (node==db or starter and node==peers[0] and not mixed_mib or register_images and not starter and node in peers):
                load(applications.result())
            load(images.result())
            if register_images or (register_postgres and node in (db,peers[0])):
                import runtime_catalog
                arch = lab.docker("exec",cid,"uname","-m")
                runtime_catalog.register(lambda *cmd:lab.docker("exec",cid,*cmd),
                                         "linux/"+{"aarch64":"arm64","x86_64":"amd64"}[arch],
                                         postgres_only=elastic_pg.IMAGE if register_postgres else None)
            print("loaded",node,flush=True)
        def call(*args,body=None,timeout=210):
            if isolation or network_policy or register_images:
                from v3_isolation_smoke import request
                return request(server,args,body,timeout)
            try:
                return p8_upgrade.docker("exec","-i",server,"kubectl","-n","lab",*args,data=body,timeout=timeout).encode()
            except (RuntimeError,subprocess.TimeoutExpired):
                raise RuntimeError("kubectl failed: "+" ".join(args[:3])) from None
        def node_http(ip,port,path,timeout,limit):
            # Only transport differs on Docker Desktop. Return real status
            # and bytes to the same validators used on the K3s host.
            import base64
            script="""const http=require('http')
const [host,port,path,timeout,limit]=process.argv.slice(1)
const timer=setTimeout(()=>process.exit(1),Number(timeout)*1000)
http.get({host,port,path,agent:false,headers:{Connection:'close'}},res=>{
  let size=0; const chunks=[]
  res.on('data',chunk=>{if((size+=chunk.length)>Number(limit)) process.exit(1); chunks.push(chunk)})
  res.on('end',()=>{
    clearTimeout(timer)
    console.log(JSON.stringify([res.statusCode,Buffer.concat(chunks).toString('base64')]))
  })
})"""
            status,body=json.loads(p8_upgrade.docker("run","--rm","--pull=never","--network","container:"+server,
                "--read-only","--cap-drop=ALL","--user","node","node:24-alpine","node","-e",script,
                ip,str(port),path,str(timeout),str(limit),timeout=timeout+6))
            return status,base64.b64decode(body,validate=True)
        call.node_http=node_http
        def registered():
            # Surface image and startup errors before the registration timeout.
            if tasks[0].done() and tasks[0].exception():
                raise RuntimeError("K3s bootstrap failed before registration") from tasks[0].exception()
            # Even a token probe via docker exec can interrupt cgroup setup.
            return server_ready.is_set() and lab.docker(
                "exec",server,"test","-s","/var/lib/rancher/k3s/server/agent-token")==""
        def save_images(role,*images):
            if cpu_metrics:
                images=(*images,cpu_metrics)
            archive=root/role
            lab.docker("save","-o",str(archive),"rancher/mirrored-pause:3.6",*images,timeout=300)
            return archive
        with ThreadPoolExecutor(4+len(peers)+len(extra)) as workers:
            database=workers.submit(save_images,"data",elastic_pg.IMAGE,v3_pool.IMAGE,v3_metrics.IMAGE,
                                    *extra_data_images,*([workloads.REST_IMAGE] if readers else []))
            applications=workers.submit(save_images,"apps",elastic_services.SOCIAL_AUTH,elastic_services.IMAGES["storage"],
                elastic_services.IMAGES["realtime"],workloads.REST_IMAGE,workloads.FUNCTIONS_IMAGE,v3_metrics.PROMETHEUS,*extra_images)
            if mixed_mib:
                mixed_images=workers.submit(save_images,"mixed",elastic_pg.IMAGE,v3_pool.IMAGE,v3_metrics.IMAGE,
                                            elastic_services.SOCIAL_AUTH,elastic_services.IMAGES["realtime"],
                                            workloads.REST_IMAGE,workloads.FUNCTIONS_IMAGE)
                pause=workers.submit(save_images,"pause")
            if worker_memory:
                worker_images=workers.submit(save_images,"worker",workloads.REST_IMAGE,workloads.FUNCTIONS_IMAGE)
            if meter_images:
                adapters=workers.submit(save_images,"meter",*meter_images)
            tasks=[workers.submit(launch,server,applications if server==app else database)]
            lab.wait(registered)
            if not evolving:
                tasks.extend(workers.submit(launch,node,applications if node==app or (meter_worker and node==extra[-1]) else database)
                         for node in [app,db,*peers,*extra] if node!=server)
            for task in tasks:
                task.result()
        if not install_single:
            call("create","namespace","lab")
        call("wait",*("node/"+n for n in ([db] if evolving else [db,app,*peers,*extra])),"--for=condition=Ready","--timeout=60s")
        if cpu_metrics:
            lab.wait(lambda:bool(call("get","-n","kube-system","deployment/metrics-server","--ignore-not-found","-o","name")))
            call("set","image","-n","kube-system","deployment/metrics-server","metrics-server="+cpu_metrics)
        uid=json.loads(call("get","namespace/kube-system","-o","json"))["metadata"]["uid"]
        args=argparse.Namespace(name="shop",namespace="lab",authorize_cluster=uid,database_node=db,application_node=app,
            s3_files=certs/"inputs",init_supabase=True,functions_dir=functions_dir,project_origin="https://app.example.test",
            social_site_origin="https://site.example.test",manual_linking=True,allow_signup=False)
        if meter_worker or meter_images:
            args.meter_node=extra[-1]
        args.replica_node=peers
        if recovery:
            args.restore_node=extra[-1]
        if readers:
            args.reader_node=extra[:readers]
            args.read_policy=reader_policy if reader_policy is not None else dict(eventualTables=['catalog_items'],upRps=3,downRps=1,upSamples=2,downSamples=3,cooldown=reader_cooldown,maxLagBytes=65536)
        if install_single:
            assert evolving
            install_single(call,args,db,certs/"journal")
        with checkpoint.locked(certs/"journal") as journal:
            try:
                if evolving:
                    single=argparse.Namespace(**dict(vars(args),single=True,application_node=db,replica_node=[],reader_node=[],read_policy=None))
                    if not install_single:
                        v3.install(call,single,journal,lab_aliases=True)
                    print("single node ready",flush=True)
                    def join(only=None):
                        if starter or worker_memory:
                            if starter and recovery and only == "restore":
                                launch(args.restore_node,database)
                                call("wait","node/"+args.restore_node,"--for=condition=Ready","--timeout=90s")
                                return
                            roles=[(app,"worker")] if worker_memory else [(peers[1],"witness"),(peers[0],"mixed")]
                            if meter_images and only=="worker":
                                roles=[(node,"worker") for node in extra]
                            for n,role in roles:
                                if only and role != only:
                                    continue
                                images = worker_images if worker_memory else database
                                if meter_images and role=="worker":
                                    images = adapters
                                elif mixed_mib:
                                    images = mixed_images if role=="mixed" else pause
                                launch(n,images)
                                # A pause-only import can finish before node registration.
                                def registered_member():
                                    try:
                                        return bool(call("get","node/"+n,"--ignore-not-found","-o","name").strip())
                                    except RuntimeError:
                                        return False
                                lab.wait(registered_member,seconds=90)
                                call("wait","node/"+n,"--for=condition=Ready","--timeout=90s")
                                import cluster_join
                                ip=lab.docker("inspect","-f","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",n)
                                # The Manager can add the witness after the installation
                                # writer has handed off its lock to the release guard.
                                cluster_join._admit(call,n,ip,guard,checkpoint.snapshot(journal.path)["operation"],role)
                                print("admitted",role,flush=True)
                            return
                        with ThreadPoolExecutor(3+readers) as pool:
                            jobs=[pool.submit(launch,n,applications if n==app else database) for n in [app,*peers,*extra]]
                            for job in jobs:
                                job.result()
                        call("wait",*("node/"+n for n in [app,*peers,*extra]),"--for=condition=Ready","--timeout=60s")
                    if after_evolution is None:
                        return ha_verify(call,args,journal,join)
                    ha_verify(call,args,journal,join)
                    installed = journal.read()
                else:
                    v3.install(call,args,journal,lab_aliases=True)
                    print("all deployments ready",flush=True)
                    (ha_verify or app_verify or verify)(call,args,journal)
                    if after_install is not None:
                        installed=journal.read()
            except Exception:
                if ssh_hosts is not None:
                    for node in [server, *peers]:
                        state = subprocess.run(['docker','inspect','-f','{{.State.ExitCode}}',node],capture_output=True)
                        if state.returncode==0:
                            import re
                            logs = subprocess.run(['docker','logs','--tail','20',node],capture_output=True)
                            for line in (logs.stdout+logs.stderr).decode(errors='replace').splitlines():
                                if re.search("fatal|leadership lost|leader election lost|panic:|failed to renew",line,re.I):
                                    print(node, re.sub(r'[A-Za-z0-9_/+=.-]{32,}', '[redacted]',line[:280]),flush=True)
                try:
                    print(call("get","pods","-o","wide").decode(),flush=True)
                except RuntimeError:
                    print("Kubernetes diagnostics unavailable",flush=True)
                if isolation and sys.stdin.isatty():
                    import select
                    import traceback
                    traceback.print_exc()
                    print("Stopped. Retaining isolated nodes for read-only diagnostics for up to 180s.",flush=True)
                    select.select([sys.stdin],[],[],180)
                raise

        # Finish the installation writer before starting independent Manager
        # processes. Never share a writer descriptor with a backup reader.
        handed_off=after_evolution or after_install
        if handed_off is not None:
            if checkpoint.snapshot(journal.path)!=installed:
                raise ValueError("lab installation changed before handoff")
            return handed_off(call,args,journal.path,installed)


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

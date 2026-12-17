"""Docker-only starter exercise, without cloud APIs or host cluster credentials."""
import json
import secrets
import subprocess as sp
import sys
import tempfile
import time
from contextlib import ExitStack
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import capacity
import starter
from ecs import require
from p8_control import docker, runtime_ready, state, BOX, OLD
from ess_cold_smoke import until, ip

PG = "postgres:16"
IMAGE = "rancher/k3s:"+OLD


def run():
    full = "--full" in sys.argv
    prefix = "sbi-start-"+secrets.token_hex(4)
    names = {k:prefix+"-"+k for k in starter.LIMITS}
    ids = {}
    def event(stage, **kw):
        print(json.dumps(dict(stage=stage, **kw)),flush=True)
    with ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        network = docker("network","create","--internal",prefix)
        stack.callback(docker,"network","rm",network)
        gateway = docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",network)
        images_db = [PG]
        if full:
            import elastic_pg, elastic_services, workloads
            docker("save","-o",str(root/"rest"),workloads.REST_IMAGE)
            images_db = [elastic_pg.IMAGE, elastic_services.SOCIAL_AUTH, elastic_services.IMAGES["storage"],
                         elastic_services.IMAGES["realtime"], workloads.REST_IMAGE, workloads.FUNCTIONS_IMAGE]
        for kind,images in (("base",[BOX,"rancher/mirrored-pause:3.6"]),("db",images_db)):
            docker("save","-o",str(root/kind),*images)
        def clean(k,cid):
            if ids.get(k)==cid:
                docker("rm","-fv",cid)
                del ids[k]
        def kub(*args,body=None,via="b"):
            return sp.run(["docker","exec","-i",ids[via],"kubectl","--request-timeout=5s",*args],
                          input=body,stdout=sp.PIPE,stderr=sp.PIPE,check=True,timeout=12).stdout.decode().strip()
        def create(obj):
            kub("create","-f","-",body=json.dumps(obj).encode())
        def launch(k):
            cpu,mem = starter.LIMITS[k]
            first = "b" if full else "a"
            endpoint = "b" if full or k=="c" and not state(ids["a"])["Running"] else "a"
            opts = (["agent"] if k=="c" else ["server","--disable=traefik,servicelb,metrics-server,local-storage,coredns",
                                               "--disable-network-policy"])
            env = []
            if full and k in ("a","b"):
                opts += ["--kube-controller-manager-arg=node-monitor-grace-period=22s",
                         "--kube-controller-manager-arg=node-monitor-period=2s",
                         "--kubelet-arg=node-status-update-frequency=4s"]
                env = ["-e","GOGC=25","-e","GOMEMLIMIT=320MiB","-e","GOMAXPROCS=2","-e","GODEBUG=disablethp=1"]
            if k==first:
                opts += ["--cluster-init"]
            else:
                opts += ["--server","https://"+ip(ids[endpoint])+":6443","--token-file","/run/token"]
            if k=="w":
                opts += ["--disable-agent","--disable-scheduler","--disable-controller-manager","--disable-apiserver"]
            cmd = 'ip route add default via "$1"; shift; '
            if k!=first:
                cmd += 'until test -s /run/token; do sleep .1; done; '
            cid = docker("run","-d","--pull=never","--network",network,"--name",names[k],
                         "--hostname",names[k],"--privileged","--cpus",str(cpu),"--memory",str(mem)+"m",
                         "--memory-swap",str(mem)+"m","--tmpfs","/run","--tmpfs","/var/run",
                         *env,"--entrypoint","sh",IMAGE,"-ec",cmd+'exec k3s "$@"',"boot",gateway,*opts,
                         "--node-name",names[k])
            ids[k]=cid
            stack.callback(clean,k,cid)
            if k!=first:
                token = docker("exec",ids[endpoint],"cat","/var/lib/rancher/k3s/server/"+("agent-token" if k=="c" else "token"))
                kubcmd = ["docker","exec","-i",cid,"sh","-ec","umask 077; cat >/run/key; mv /run/key /run/token"]
                sp.run(kubcmd,input=token.encode(),check=True,timeout=10)
            if k=="w":
                until(lambda: docker("exec",cid,"test","-s","/var/lib/rancher/k3s/server/db/etcd/member/snap/db")=="",90)
            else:
                until(lambda: runtime_ready(cid))
                for kind in (["base","rest"] if full and k=="c" else ["base"] if k=="c" else ["base","db"]):
                    with (root/kind).open("rb") as f:
                        docker("exec","-i",cid,"ctr","images","import","-",stdin=f)
                via = "b" if k=="c" else k
                until(lambda: kub("get","--raw=/readyz",via=via)=="ok")
                until(lambda: kub("wait","node/"+names[k],"--for=condition=Ready","--timeout=3s",via=via))
            event("started",role=k,cpu=cpu,MiB=mem)
        for role in (("b","a","w") if full else ("a","b","w")):
            launch(role)
        if full:
            import starter_full
            with tempfile.TemporaryDirectory(dir="/private/tmp" if sys.platform=="darwin" else None) as certs:
                starter_full.run(Path(certs),prefix,ids,names,kub,create,launch,clean,event,elastic)
        else:
            exercise(ids,names,kub,create,launch,clean,event)


def exercise(ids,names,kub,create,launch,clean,event):
    import db_promote
    password = secrets.token_hex(20)
    def pod(role,cmd):
        create(dict(apiVersion="v1",kind="Pod",metadata=dict(name="pg-"+role,labels=dict(pg=role)),
            spec=dict(nodeName=names[role],restartPolicy="Never",
                      volumes=[dict(name="store",hostPath=dict(path="/pg-starter",type="DirectoryOrCreate"))],
                      containers=[dict(name="postgres",image=PG,imagePullPolicy="Never",command=["bash","-ec",cmd],
                        volumeMounts=[dict(name="store",mountPath="/var/lib/postgresql/data")],
                        env=[dict(name=k,value=v) for k,v in dict(POSTGRES_PASSWORD=password,PGPASSWORD=password,PGCONNECT_TIMEOUT="2",
                            PGDATA="/var/lib/postgresql/data/db").items()])])))
    def sql(k,q,host=None):
        return kub("exec","-i","pg-"+k,"--","psql","-XqAt","-v","ON_ERROR_STOP=1","-U","postgres",
                   "-h",host or "127.0.0.1",body=q.encode())
    def field(kind,key):
        return kub("get",kind,"-o","jsonpath={."+key+"}")
    pod("a","exec docker-entrypoint.sh postgres -c shared_buffers=64MB -c max_connections=40 -c synchronous_commit=remote_apply")
    until(lambda: sql("a","SELECT 1")=="1")
    kub("exec","pg-a","--","bash","-ec",'''echo 'host replication postgres 10.42.0.0/16 scram-sha-256' >>"$PGDATA/pg_hba.conf"''')
    sql("a","SELECT pg_reload_conf()")
    source=field("pod/pg-a","status.podIP")
    pod("b",f'''mkdir -p "$PGDATA"; chown postgres "$PGDATA"; chmod 700 "$PGDATA"
gosu postgres pg_basebackup -D "$PGDATA" -X stream -c fast -R -d 'host={source} user=postgres application_name=standby'
exec gosu postgres postgres -D "$PGDATA" -c wal_receiver_timeout=10s -c shared_buffers=64MB -c max_connections=40''')
    until(lambda: sql("b","SELECT pg_is_in_recovery()")=="t")
    sql("a","ALTER SYSTEM SET synchronous_standby_names='standby'; SELECT pg_reload_conf()")
    until(lambda: sql("a","SELECT sync_state FROM pg_stat_replication WHERE application_name='standby'")=="sync")
    create(dict(apiVersion="v1",kind="Service",metadata=dict(name="writer"),
                spec=dict(selector=dict(pg="a"),ports=[dict(port=5432)])))
    vip=field("service/writer","spec.clusterIP")
    until(lambda: sql("b","SELECT pg_is_in_recovery()",vip)=="f")
    sql("b","CREATE TABLE orders(id int primary key); INSERT INTO orders SELECT generate_series(1,100);",vip)
    armed=dict(primary=field("pod/pg-a","metadata.uid"),standby=field("pod/pg-b","metadata.uid"),
               system=sql("a","SELECT system_identifier FROM pg_control_system()"),
               floor=db_promote._lsn(sql("a","SELECT pg_current_wal_flush_lsn()")))
    require(sql("b","SELECT count(*) FROM orders")=="100","replication failed")
    event("synchronous",orders=100)
    elastic(ids,names,kub,create,launch,clean,event,field)
    sql("b","INSERT INTO orders VALUES(101)",vip)
    for k in ids:
        event("peak-before-fault",role=k,bytes=int(docker("exec",ids[k],"cat","/sys/fs/cgroup/memory.peak")))
    armed["floor"]=db_promote._lsn(sql("a","SELECT pg_current_wal_flush_lsn()"))
    require(sql("a","SELECT sync_state FROM pg_stat_replication WHERE application_name='standby'")=="sync",
            "lost synchronous replica")
    original=ids["a"]
    def takeover():
        failures=0
        deadline=time.monotonic()+90
        while failures<3:
            require(time.monotonic()<deadline,"no confirmed failure")
            try:
                sql("b","SELECT 1",source)
                failures=0
            except (sp.CalledProcessError,sp.TimeoutExpired):
                failures+=1
            time.sleep(.3)
        fenced=state(original)["Status"]=="exited"
        require(fenced,"old writer still active")
        until(lambda: kub("create","configmap","promotion-claim","--from-literal=target="+armed["standby"])!="")
        majority=field("configmap/promotion-claim","data.target")==armed["standby"]
        def caught():
            raw=sql("b","SELECT system_identifier,pg_is_in_recovery(),pg_is_wal_replay_paused(), "
                        "EXISTS(SELECT FROM pg_stat_wal_receiver),pg_last_wal_receive_lsn(),pg_last_wal_replay_lsn() FROM pg_control_system()")
            system,recovery,paused,connected,received,replay=raw.split("|")
            if connected!="f" or received!=replay:
                return False
            return starter.can_promote(armed,dict(system=system,standby=field("pod/pg-b","metadata.uid"),
                       recovery=recovery=="t",paused=paused!="f",connected=False,
                       received=db_promote._lsn(received),replay=db_promote._lsn(replay)),fenced,majority)
        until(caught)
        require(sql("b","SELECT pg_promote(true,10)")=="t","promotion failed")
        kub("patch","service","writer","--type=merge","-p",'{"spec":{"selector":{"pg":"b"}}}')
    from concurrent.futures import ThreadPoolExecutor
    with ThreadPoolExecutor(1) as pool:
        controller=pool.submit(takeover)
        time.sleep(1)
        t=time.monotonic()
        docker("kill",original)
        event("primary-killed")
        controller.result()
    until(lambda:sql("b","SELECT pg_is_in_recovery()",vip)=="f")
    sql("b","INSERT INTO orders VALUES(102)",vip)
    require(sql("b","SELECT array_agg(id ORDER BY id)=ARRAY(SELECT generate_series(1,102)) FROM orders",vip)=="t","order mismatch")
    event("promoted",seconds=round(time.monotonic()-t,2),orders=102)
    elastic(ids,names,kub,create,launch,clean,event,field,via="b")
    require(state(original)["Status"]=="exited" and sql("b","SELECT count(*) FROM orders",vip)=="102",
            "old primary restarted or writer unavailable")
    for role in ("b","w"):
        require(state(ids[role])["Running"] and not state(ids[role])["OOMKilled"],"survivor failed")
        event("memory",role=role,peak=int(docker("exec",ids[role],"cat","/sys/fs/cgroup/memory.peak")))


def elastic(ids,names,kub,create,launch,clean,event,field,via="a",rest=None):
    namespace = ["-n","lab"] if rest else []
    if rest:
        rest["nodeSelector"]={"kubernetes.io/hostname":names["c"]}
        rest["terminationGracePeriodSeconds"]=1
        create(dict(apiVersion="v1",kind="Pod",metadata=dict(name="burst",namespace="lab"),spec=rest))
    else:
        create(dict(apiVersion="v1",kind="Pod",metadata=dict(name="burst"),spec=dict(
        nodeSelector={"kubernetes.io/hostname":names["c"]}, containers=[dict(name="web",image=BOX,
        imagePullPolicy="Never",command=["sh","-ec","echo shared >/tmp/index.html; exec httpd -f -p 8080 -h /tmp"])])))
    until(lambda: field("pod/burst","status.conditions[0].reason")=="Unschedulable")
    history={}
    for _ in range(30):
        pods=json.loads(kub("get","pods",*namespace,"-o","json"))["items"]
        pending=[p for p in pods if p["metadata"]["name"]=="burst"]
        signal="down" if not pending else "up" if pending[0]["status"]["phase"]=="Pending" else "hold"
        action,history=capacity.decide(dict(signal=signal),history,time.monotonic(),2,2,3,min_interval=1)
        if action=="up" and "c" not in ids:
            t=time.monotonic()
            launch("c")
            until(lambda:field("pod/burst","status.phase")=="Running")
            addr=field("pod/burst","status.podIP")
            if rest:
                url = "http://"+addr+":3000/orders?select=id&order=id"
                until(lambda:json.loads(docker("exec",ids[via],"wget","-T","3","-qO-",url))==[{"id":i} for i in (42,43,44)])
                event("burst-orders",role="c",orders=3)
            else:
                until(lambda:docker("exec",ids[via],"wget","-T","2","-qO-","http://"+addr+":8080/")=="shared")
            event("scale-out",via=via,seconds=round(time.monotonic()-t,2))
            low=time.monotonic()
            kub("delete","pod/burst",*namespace,"--grace-period=1","--wait=false")
            history={"lastChange":time.monotonic()}
        if action=="down" and "c" in ids:
            kub("cordon",names["c"])
            kub("drain",names["c"],"--ignore-daemonsets","--timeout=5s")
            event("peak-before-release",role="c",bytes=int(docker("exec",ids["c"],"cat","/sys/fs/cgroup/memory.peak")))
            clean("c",ids["c"])
            kub("delete","node",names["c"])
            event("scale-in",via=via,seconds=round(time.monotonic()-low,2))
            return
        time.sleep(1.1)
    raise RuntimeError("scaling timeout")


if __name__=="__main__":
    try:
        run()
    except sp.CalledProcessError as e:
        print((e.stderr or b"").decode()[-600:],file=sys.stderr)
        raise

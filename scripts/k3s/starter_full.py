"""Run the resident failover loop against the resource-limited local cluster."""
import subprocess
import statistics
import argparse, base64, json, secrets, time, threading
from concurrent.futures import ThreadPoolExecutor
import checkpoint, compute, elastic_host
import elastic_pg as pg
import core_pg as ha
import core_failover
import core_apps_smoke as checks
import p8_control as lab
import p8_upgrade as dockerlab


def run(root,prefix,ids,names,kub,create,launch,clean,event,elastic):
    kub("create","ns","lab")
    host,access = names["a"],names["b"]
    def memory(point):
        # cgroup v2 working set excludes inactive file cache, anon excludes shared buffers.
        samples = {k:[] for k in ("a","b","w")}
        for i in range(5):
            if i:
                time.sleep(1)
            for k,rows in samples.items():
                raw = lab.docker("exec",ids[k],"sh","-ec",
                    "cd /sys/fs/cgroup; cat memory.current memory.stat")
                current,*lines = raw.splitlines()
                stat = {key:int(value) for key,value in (line.split() for line in lines)}
                rows.append((int(current)-stat["inactive_file"],stat["anon"],stat["file"]))
        for k,rows in samples.items():
            work,anon,files = [round(statistics.median(col)/1048576,1) for col in zip(*rows)]
            event("resident",role=k,point=point,workMiB=work,anonMiB=anon,fileMiB=files)

    class Timeline:
        read = lambda self: journal.read()
        last = None
        def write(self,record):
            journal.write(record)
            state = record["database"]["failover"]
            phase = state["phase"]
            if self.last != phase and self.last is not None:
                event("phase",previous=self.last,next=phase,elapsed=round(time.monotonic()-start,3))
            self.last = phase

    def call(*args, body=None, timeout=300):
        if args[0]=="create" and body:
            obj = json.loads(body)
            if obj.get("kind")=="Deployment":
                # This isolated drill runs without CoreDNS. Supply only a documentation address.
                obj["spec"]["template"]["spec"]["hostAliases"]=[dict(ip="192.0.2.10",hostnames=["login.example.com"])]
                body = json.dumps(obj).encode()
        try:
            return dockerlab.docker("exec", "-i", access, "kubectl", "-n", "lab", *args,
                                    data=body,timeout=timeout).encode()
        except subprocess.TimeoutExpired:
            raise ValueError("kubectl timed out") from None
    def prepare(path, owner):
        dockerlab.docker("exec", host, "sh", "-ec",
            'mkdir -p "$1"; echo "$2" >"$1/owner"; touch "$1/first"; chown -R 100:101 "$1"; chmod 700 "$1"',
            "prepare", str(path), owner)
    args = argparse.Namespace(name="shop", secret="app", namespace="lab", project_origin="https://app.example.test",
                              init_supabase=True)
    uid = kub("get", "ns", "kube-system", "-o", "jsonpath={.metadata.uid}")
    nodes = sorted(compute.nodes.discover(call),key=lambda n:n["name"]!=host)
    cfg = compute.initial_policy(uid, nodes[:1],starter=True)
    record = dict(operation=secrets.token_hex(16), cluster=uid, name="shop", namespace="lab")
    record["project"] = args.project_origin
    args.s3_files = root/"inputs"
    args.social_site_origin = "https://site.example.test"
    args.manual_linking = True
    def isolate(action):
        for chain,direction in (("PREROUTING","-i"),("OUTPUT","-o")):
            lab.docker("exec",host,"iptables","-t","raw",action,chain,direction,"eth0","-j","DROP")
    def transport(node, args, body):
        compute.require(node["name"]==host,"wrong management target")
        before = time.monotonic()
        proof = dockerlab.docker("exec","-i",host,"sh","-s","--",*args,data=body).encode()
        event("retirement",seconds=round(time.monotonic()-before,3))
        return proof
    def field(kind,key):
        return kub("get",kind,"-n","lab","-o","jsonpath={."+key+"}")
    with checks.minio(root,prefix), checkpoint.locked(root/"host") as journal, checkpoint.locked(root/"pool") as state:
        pool = compute.Pool(call,state,cfg,"lab","shop")
        pool.pause(True,time.time())
        pool.bind_cores([{k:n[k] for k in ("name","uid","ip")} for n in nodes[1:]],time.time())
        pg.install(call,args,record,journal,nodes[0],elastic_host.create,prepare)
        sql = lambda query,name="shop-pg":ha.sql(call,name,"postgres",query)
        sql("CREATE TABLE orders(id int primary key); INSERT INTO orders VALUES (42)")
        event("primary")
        ha.install(pool,record,journal,True)
        compute.require(sql("SHOW wal_sender_timeout")==ha.STARTER_TIMEOUT and
                        sql("SHOW wal_receiver_timeout","shop-pg-g1")==ha.STARTER_TIMEOUT,"WAL timeouts not active")
        import workloads
        vip = json.loads(call("get","service/shop-pg","-o","json"))["spec"]["clusterIP"]
        for item in workloads.render("lab","shop","app",pool=4)["items"]:
            if item["kind"]=="Deployment":
                spec=item["spec"]["template"]["spec"]
                spec["nodeName"]=access
                spec["hostAliases"]=[dict(ip=vip,hostnames=["shop-pg.lab.svc.cluster.local"])]
                if item["metadata"]["name"]=="shop-rest":
                    burst = dict(spec)
                    del burst["nodeName"]
            create(item)
        def frontend():
            for component in ("rest","functions"):
                call("rollout","status","deployment/shop-"+component,"--timeout=120s")
            for component,path in (("rest",":3000/orders?select=id"),("functions",":9000/health")):
                address=json.loads(call("get","service/shop-"+component,"-o","json"))["spec"]["clusterIP"]
                lab.wait(lambda:lab.docker("exec",access,"wget","-T","3","-qO-","http://"+address+path)
                         .startswith("[" if component=="rest" else "ok"),seconds=60)
            event("frontend-ready")
        sql("GRANT SELECT ON orders TO anon")
        frontend()
        session = checks.verify(call,"shop-pg",None)
        memory("normal")
        stop = threading.Event()
        with ThreadPoolExecutor(1) as worker:
            future = worker.submit(core_failover.watch,Timeline(),uid,lambda record:[call],transport,stop.is_set,stop.wait)
            try:
                def wait_for(predicate):
                    def ready():
                        if future.done():
                            future.result()
                            raise RuntimeError("controller exited")
                        return predicate(journal.read()["database"].get("failover",{}))
                    limit=time.monotonic()+240
                    while not ready():
                        compute.require(time.monotonic()<limit,"controller phase timed out")
                        time.sleep(.1)
                wait_for(lambda s:s.get("armed"))
                sql("GRANT SELECT,INSERT ON orders TO authenticator; INSERT INTO orders VALUES (43)")
                start=time.monotonic()
                isolate("-I")
                event("partition")
                wait_for(lambda s:s.get("phase")=="returning")
                writer="shop-pg-g1"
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
                event("takeover",seconds=round(time.monotonic()-start,2))
                compute.require(sql("SHOW wal_sender_timeout",writer)==ha.STARTER_TIMEOUT,"sender timeout lost on promotion")
                checks.verify(call,writer,session)
                frontend()
                memory("promoted")
                isolate("-C")
                elastic(ids,names,kub,create,launch,clean,event,field,via="b",rest=burst)
                start=time.monotonic()
                isolate("-D")
                wait_for(lambda s:s.get("generation")==1 and s.get("armed"))
                current=journal.read()["database"]["failover"]
                compute.require(current["followers"][0]["name"]==host,"old primary missing")
                sql("INSERT INTO orders VALUES(45)",writer)
                for replica in (writer,"shop-pg-g2"):
                    lab.wait(lambda:sql("SELECT array_agg(id ORDER BY id) FROM orders",replica)=="{42,43,44,45}",seconds=30)
                event("rejoined",seconds=round(time.monotonic()-start,2))
                memory("restored")
                for k in ("a","b","w"):
                    events = dict(line.split() for line in lab.docker("exec",ids[k],"cat","/sys/fs/cgroup/memory.events").splitlines())
                    compute.require(events["oom_kill"]=="0","OOM killed a process on "+k)
                    event("memory",role=k,oomKills=0,peak=int(lab.docker("exec",ids[k],"cat","/sys/fs/cgroup/memory.peak")))
            finally:
                stop.set()

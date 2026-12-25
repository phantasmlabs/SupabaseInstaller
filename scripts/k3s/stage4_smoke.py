"""Disposable V3 lab only. Exercise the bound settings path and HTTPS candidates."""
import json
from pathlib import Path
import tempfile
import threading

import project_worker
import v3_manager_settings as settings


def worker(call,args,journal):
    root = journal.read()
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    fn = "deployment/shop-functions"
    dep = get(fn)
    p = object.__new__(project_worker.Project)
    p.call,p.lock = call,threading.Lock()
    p.id = "ha.k3s-"+root["operation"]
    p.cfg = dict(project=p.id,v3View=True,independentApps=True,runtimeWrite=True,functionWrite=True,
                 api=args.project_origin,namespace=args.namespace,application="shop",
                 uid=dep["metadata"]["uid"],cluster=args.authorize_cluster,
                 workerBudget=dict(parallelism=1,totalMs=410000,idleMs=160000))
    def read():
        return settings.handle(p,{})["settings"]
    before = read()
    def save(values):
        return settings.handle(p,dict(change=dict(key="batch",revision=before["revision"],
                                                  value=json.dumps(values))))["settings"]
    values = dict(memoryLimitMb="144",workerTimeoutMs="90000")
    for bad in (dict(memoryLimitMb="4096"),dict(workerTimeoutMs="160000"),dict(workerTimeoutMs="0999")):
        try:
            save(bad)
        except ValueError:
            continue
        raise AssertionError("unsafe edit accepted")
    assert get(fn)["metadata"]["generation"]==dep["metadata"]["generation"]
    save(values)
    try:
        save(values)
    except settings.StaleRevision:
        pass
    else:
        raise AssertionError("stale revision accepted")
    def check():
        call("rollout","status",fn,"--timeout=90s")
        import time
        for _ in range(30):
            s = read()
            if s["applied"]==s["revision"]:
                break
            time.sleep(1)
        assert s["revision"]==s["applied"]==before["revision"]+1 and values.items()<=s["values"].items()
        data = settings.workers.source(p,get(fn))[3]
        assert data["customer.index.ts"]=='Deno.serve(()=>new Response("customer-ok"))'
        probe = """const url='http://'+process.argv[1]+':9000/customer';
        (async()=>{if((await fetch(url)).status!=401)process.exit(1)
        const r=await fetch(url,{headers:{Authorization:'Bearer '+process.env.ANON_KEY}})
        if(await r.text()!=='customer-ok')process.exit(1)})()"""
        call("exec","deployment/shop-storage","--","node","-e",probe,get("service/shop-functions")["spec"]["clusterIP"])
    check()
    call("rollout","restart",fn)
    check()
    print("Worker revision, rejected edits, restart and authorized customer function verified")




def setup(call,args,journal):
    import core_apps_smoke
    import core_pg
    import subprocess
    import standard_gateway as gateway
    root = journal.read()
    addresses = gateway.upstreams(call,root)
    keys = gateway.legacy_keys(call,root)
    session = core_apps_smoke.verify(call,"shop-storage",None)
    core_pg.sql(call,"shop-pg","supabase_admin","""CREATE TABLE edge_orders(id int primary key,customer uuid);
    ALTER TABLE edge_orders ENABLE ROW LEVEL SECURITY;
    GRANT SELECT ON edge_orders TO anon,authenticated;
    GRANT ALL ON edge_orders TO service_role;
    CREATE POLICY own ON edge_orders FOR SELECT USING (customer=auth.uid());
    INSERT INTO edge_orders VALUES (1,'"""+session["id"]+"'),(2,NULL)")
    call("rollout","restart","deployment/shop-rest")
    call("rollout","status","deployment/shop-rest","--timeout=90s")
    gen = """const crypto=require("crypto"), {publicKey,privateKey}=crypto.generateKeyPairSync("ec",{namedCurve:"P-256"})
    const kid=crypto.randomBytes(16).toString("base64url")
    const pub={...publicKey.export({format:"jwk"}),kid,alg:"ES256",use:"sig"}
    const obj={pub}
    const part=x=>Buffer.from(JSON.stringify(x)).toString("base64url")
    for(const [name,role] of [["anonKeyAsymmetric","anon"],["serviceRoleKeyAsymmetric","service_role"]]){
      const text=part({kid,alg:"ES256",typ:"JWT"})+"."+part({iss:"supabase",role,exp:Math.floor(Date.now()/1000)+3600})
      obj[name]=text+"."+crypto.sign("sha256",Buffer.from(text),{key:privateKey,dsaEncoding:"ieee-p1363"}).toString("base64url")
    }
    for(const [key,prefix] of [["supabasePublishableKey","sb_publishable_"],["supabaseSecretKey","sb_secret_"]]){
      const raw=prefix+crypto.randomBytes(16).toString("base64url")
      obj[key]=raw+"_"+crypto.createHash("sha256").update("supabase-self-hosted|"+raw).digest("base64url").slice(0,8)
    }
    console.log(JSON.stringify(obj))"""
    opaque = json.loads(subprocess.check_output(["node","-e",gen]))
    p = object.__new__(project_worker.Project)
    p.id = "ha.k3s-"+root["operation"]
    p.call = call
    fn = "deployment/shop-functions"
    dep = p.get(fn)
    p.cfg = dict(project=p.id,v3View=True,independentApps=True,functionWrite=True,dispatcherEnv=True,
                 namespace=args.namespace,application="shop",uid=dep["metadata"]["uid"],cluster=args.authorize_cluster,
                 workerBudget=dict(parallelism=1,totalMs=410000,idleMs=160000))
    p.functions(dict(action="upgradeDispatcher"))
    call("rollout","status",fn,"--timeout=90s")
    dep = p.get(fn)
    settings.patch(p,fn,dep,[dict(op="add",path="/spec/template/spec/containers/0/env/-",
                         value=dict(name="HA_EDGE_EC_PUBLIC",value=json.dumps(opaque["pub"])))])
    call("rollout","status",fn,"--timeout=90s")
    wait_workers(p,fn)
    return addresses,keys,opaque,session


def wait_workers(p,fn):
    import time
    for _ in range(30):
        if settings.workers.applied(p,p.get(fn)):
            return
        time.sleep(1)
    raise ValueError("Worker replicas did not converge")


def gate(call,args,journal,seed):
    p = object.__new__(project_worker.Project)
    p.call = call
    p.id = "ha.k3s-"+journal.read()["operation"]
    p.cfg = dict(namespace=args.namespace,application="shop",
                 workerBudget=dict(parallelism=1,totalMs=410000,idleMs=160000))
    wait_workers(p,"deployment/shop-functions")
    print("All worker pods verified",flush=True)
    import subprocess
    import time
    import standard_gateway as gateway
    import standard_envoy as envoy
    addresses,keys,opaque,session = seed
    addresses = dict(addresses,**{"system-bgsgs":"127.0.0.1:9000"})
    def docker(*args,data=None):
        result = subprocess.run(["docker",*args],input=data,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=45)
        if result.returncode:
            raise RuntimeError(result.stdout[:150] if data else result.stderr[:200])
        return result.stdout.decode().strip()
    net = "container:"+args.application_node
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory).resolve()
        subprocess.run(["openssl","req","-x509","-nodes","-newkey","rsa:2048","-days","1","-subj","/CN=shop.test",
                        "-addext","subjectAltName=DNS:shop.test","-out",str(path/"tls.crt"),"-keyout",str(path/"tls.key")],
                       stderr=subprocess.DEVNULL,check=True)
        (path/"nginx.conf").write_bytes(gateway.configuration("shop.test","a",keys,addresses))
        (path/"opaque.conf").write_bytes(gateway.auth.rules(opaque))
        (path/"envoy.json").write_bytes(envoy.configuration("shop.test","a",keys,addresses,opaque))
        probe = Path(__file__).with_name("stage4_probe.cjs").read_text()
        def check(mode,order):
            return json.loads(docker("run","--pull=never","--rm","-i","--network",net,
                "--entrypoint","node","supabase/storage-api:v1.60.4","-e",probe,
                data=json.dumps(dict(keys=keys,opaque=opaque,session=session,ca=(path/"tls.crt").read_text(),
                                     mode=mode,order=order)).encode()))
        for image,cmd in (("nginx:alpine",["nginx","-c","/cfg/nginx.conf","-g","daemon off;"]),
                          (envoy.IMAGE,["/usr/local/bin/envoy","-c","/cfg/envoy.json","--concurrency","1","-l","error"])):
            cid = docker("run","--rm","--pull=never","-d","--network",net,"--cpus","1","--memory","96m",
                         "-v",str(path)+":/cfg:ro","--entrypoint",cmd[0],image,*cmd[1:])
            try:
                time.sleep(1)
                print(image,check("verify",int(time.time_ns()%1000000000)),flush=True)
                for _ in range(3):
                    stats = check("bench",0)
                    print(image,stats,docker("stats","--no-stream","--format","{{.CPUPerc}} {{.MemUsage}}",cid),flush=True)
                print(image,check("extra",int(time.time_ns()%1000000000)),flush=True)
                print(docker("top",cid,"-eo","pid,rss,pcpu,comm"),flush=True)
                started=time.monotonic()
                docker("restart","-t","1",cid)
                time.sleep(0.5)
                print(image,check("reconnect",0),"restart+client seconds",round(time.monotonic()-started,2),flush=True)
            finally:
                subprocess.run(["docker","stop","-t","2",cid],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)

def drill(call,args,journal):
    worker(call,args,journal)
    gate(call,args,journal,setup(call,args,journal))


if __name__ == "__main__":
    import v3_smoke
    with tempfile.TemporaryDirectory() as root:
        path = Path(root)/"customer"
        path.mkdir()
        (path/"index.ts").write_text('Deno.serve(()=>new Response("customer-ok"))')
        v3_smoke.run(app_verify=drill,ssh_hosts={},functions_dir=root)

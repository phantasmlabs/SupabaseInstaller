"""Isolated K3s 3 -> 1 -> 3 rehearsal with genuine etcd and PostgreSQL, fake ECS and external probes."""
import argparse
import hashlib
import ipaddress
import json
from pathlib import Path
import secrets
import sys
import tempfile
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
import compute
from compute import require
import core_members as members
import core_pg as ha
import core_failover as fail
import core_shrink
import elastic_host
import elastic_pg as pg
import p8_control as lab
import p8_upgrade as dockerlab


def exercise(root,etcdctl,moved=False,social=False):
    archive = root/"images.tar"
    extra = []
    if social:
        import core_social_smoke
        import core_apps_smoke
        import elastic_services
        core_social_smoke.build(root)
        extra = [*elastic_services.IMAGES.values(),elastic_services.SOCIAL_AUTH]
    lab.docker("save","-o",str(archive),lab.BOX,"rancher/mirrored-pause:3.6",pg.IMAGE,*extra)

    def enroll(kub,join,gateway):
        kub("create","ns","lab")
        host = kub("get","nodes","-o","jsonpath={.items[0].metadata.name}")
        lab.docker("cp",str(etcdctl),host+":/bin/etcdctl")
        def call(*args,body=None):
            if social and args[0]=="create" and body:
                obj=json.loads(body)
                if obj.get("kind")=="Deployment":
                    spec=obj["spec"]["template"]["spec"]
                    spec["hostAliases"]=[dict(ip="192.0.2.10",hostnames=["login.example.com"])]
                    login.auth(spec)
                    body=json.dumps(obj).encode()
            return dockerlab.docker("exec","-i",host,"kubectl","-n","lab",*args,data=body).encode()
        uid = kub("get","ns","kube-system","-o","jsonpath={.metadata.uid}")
        cfg = compute.initial_policy(uid,compute.nodes.discover(call))
        def grow(start):
            for i in range(2):
                join(host+"-n"+str(i+start),str(ipaddress.ip_address(gateway)+10+start+i))
            nodes = sorted(compute.nodes.discover(call),key=lambda n:n["name"]!=host)
            pool.bind_cores([{k:n[k] for k in ("name","uid","ip")} for n in nodes[1:]],time.time())
            return nodes
        def prepare(path,owner):
            lab.docker("exec",host,"sh","-ec",
                'mkdir -p "$1"; echo "$2" >"$1/owner"; touch "$1/first"; chown -R 100:101 "$1"; chmod 700 "$1"',
                "prepare",str(path),owner)
        stopped = set()
        def run(node,args,body):
            name = node["name"]
            if body==members.STOP:
                require(name!=host and name in [t["name"] for t in targets],"wrong target")
                if name not in stopped:
                    lab.docker("stop","-t","20",name)
                    stopped.add(name)
                return b"stopped"
            require(name==host,"not anchor")
            return dockerlab.docker("exec","-i",host,"sh","-s","--",*args,data=body).encode()
        class Fake:
            def confirm(self,target):
                require(target in targets and target["name"]!=host,"protected")
            def retire(self,target):
                self.confirm(target)
                require(target["name"] in stopped,"premature release")
                return True
        tests = []
        def check(req):
            tests.append(req["stage"])
            if req["stage"] in ("local","release","single"):
                require(ha.sql(call,"shop-pg","postgres","SELECT count(*) FROM orders")=="1","lost orders")
        with compute.checkpoint.locked(root/"host") as journal, compute.checkpoint.locked(root/"pool") as state:
            pool = compute.Pool(call,state,cfg,"lab","shop")
            pool.pause(True,time.time())
            nodes = grow(0)
            targets = [dict(n,id="i-"+str(i)) for i,n in enumerate(pool.data["cores"])]
            pool.data["coreBuild"] = dict(complete=True,members=targets,digest=hashlib.sha256(b"{}").hexdigest())
            pool.save()
            args = argparse.Namespace(name="shop",secret="app",namespace="lab")
            record = dict(operation=secrets.token_hex(16),cluster=uid,name="shop",namespace="lab")
            if social:
                args.project_origin=record["project"]="https://app.example.test"
                args.init_supabase=args.allow_signup=args.manual_linking=True
                args.social_site_origin="https://site.example.test"
                args.s3_files=root/"inputs"
                login=core_social_smoke.Social(root,call,nodes,record)
            pg.install(call,args,record,journal,nodes[0],elastic_host.create,prepare)
            ha.install(pool,record,journal,True)
            ha.sql(call,"shop-pg","postgres","CREATE TABLE orders(id int primary key); INSERT INTO orders VALUES (42)")
            if social:
                login.start(manager_index=0)
                session=core_apps_smoke.verify(call,"shop-pg",None,login.target(True))
                session=core_apps_smoke.verify(call,"shop-pg",session,login.target(False))
                login.single()
            if moved:
                fail.Controller(call,journal.read(),journal).tick()
                call("scale","deployment/shop-pg","--replicas=0")
                for i in range(15):
                    controller = fail.Controller(call,journal.read(),journal)
                    print("failover",controller.tick(),flush=True)
                    if controller.s["generation"]==1:
                        break
                    time.sleep(2)
                require(controller.s["generation"]==1,"test failed to move primary")
            retry = 0
            for i in range(80):
                pool = compute.Pool(call,state,cfg,"lab","shop")
                job = core_shrink.Shrink(pool,journal,{},[Fake(),Fake()],run,check,"a"*64)
                try:
                    phase = job.tick()
                except (ValueError,RuntimeError) as exc:
                    retry += 1
                    if retry>6:
                        raise
                    print("retry",str(exc)[:130],flush=True)
                    time.sleep(3)
                    continue
                print(phase,flush=True)
                if phase=="complete":
                    break
            require(phase=="complete" and tests[-1]=="single" and len(stopped)==2,"shrink stalled")
            ha.sql(call,"shop-pg","postgres","INSERT INTO orders VALUES (43)")
            print("single-node write verified",flush=True)
            if social:
                session=core_apps_smoke.verify(call,"shop-pg",session,login.target(False))
            new_nodes=grow(2)
            ha.install(pool,journal.read(),journal,True)
            ha.sql(call,"shop-pg","postgres","INSERT INTO orders VALUES (44)")
            for suffix in ("","-b","-c"):
                ha.wait(lambda:ha.sql(call,"shop-pg"+suffix,"postgres","SELECT count(*) FROM orders")=="3")
            require(fail.Controller(call,journal.read(),journal).tick()=="watch","cannot rearm")
            if social:
                login.pair(new_nodes)
                core_apps_smoke.verify(call,"shop-pg",session,login.target(True))
            print("3 -> 1 -> 3 confirmed",flush=True)
    def scenario(kub,join,gateway):
        if not social:
            return enroll(kub,join,gateway)
        first=kub("get","nodes","-o","jsonpath={.items[0].metadata.name}")
        with core_apps_smoke.minio(root,first.rsplit("-",1)[0]):
            enroll(kub,join,gateway)
    lab.drill(3,archive,enroll=scenario)


if __name__=="__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--etcdctl",required=True,type=Path)
    parser.add_argument("--moved",action="store_true")
    parser.add_argument("--social",action="store_true")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp:
        exercise(Path(tmp),args.etcdctl,args.moved,args.social)

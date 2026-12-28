"""Opt-in managed release checks. Only run on disposable v3_smoke Docker nodes."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import base64
import json
from pathlib import Path
import re
import socket
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

import checkpoint
import cluster_join
from compute import require
import core_apps_smoke
import core_pg
import network_review
import p8_control as lab
import project_lifecycle
import project_node_guard
import project_control
import project_scaling
import project_services
import project_starter
import realtime_pair
import runtime_topology
import stage5_realtime_smoke
import v3_recovery
import workloads


class ReleaseLab:
    def __init__(self, call, args, path, installed):
        self.call,self.args,self.path=call,args,path
        self.work=path.parent
        self.network=args.database_node.removesuffix("-db")
        self.native=bool(installed["identity"].get("readers"))
        last="-c" if self.native else "-w"
        require(__debug__ and re.fullmatch("sbi-v3-[0-9a-f]{8}",self.network) and args.namespace=="lab"
                and args.name=="shop" and args.replica_node==[self.network+"-b",self.network+last]
                and (not self.native or (args.reader_node==[self.network+"-r1"]
                     and args.application_node==self.network+"-app"))
                and json.loads(lab.docker("network","inspect",self.network))[0]["Internal"]
                and self.read()==installed,"isolated lab required")
        server=installed["identity"]["app" if self.native else "db"]
        self.bound=SimpleNamespace(project="shop",namespace="lab",operation=installed["operation"],
                namespace_uid=installed["identity"]["namespaceUID"],cluster=args.authorize_cluster,
                server=server["ip"],kubeconfig="disposable")
        self.console=SimpleNamespace(args=SimpleNamespace(guard_socket=self.work/"managed.sock"),control=project_control.local())
        self.orders=0
        self.session=None

    def read(self):
        return checkpoint.snapshot(self.path)

    def live(self):
        return runtime_topology.active(self.read())

    def get(self,ref):
        return json.loads(self.call("get",ref,"-o","json"))

    def sql(self,statement):
        return core_pg.sql(self.call,self.live()["database"]["failover"]["primary"],"supabase_admin",statement)

    def request(self,req):
        """Route each one-use preview and apply through the real guard and local socket."""
        def serve():
            with listener.accept()[0] as conn, conn.makefile("rb") as stream:
                result=project_node_guard.handle(self.bound,json.loads(stream.readline(65537)))
                conn.sendall(json.dumps(result).encode()+b"\n")
        with ExitStack() as stack:
            # Only redirect host paths and the kubectl transport into the disposable lab.
            stack.enter_context(patch.object(project_starter,"_state",return_value=self.path))
            stack.enter_context(patch.object(cluster_join,"STARTER_STATE",self.work))
            stack.enter_context(patch.object(cluster_join.release,"kubectl",return_value=self.call))
            listener=stack.enter_context(socket.socket(socket.AF_UNIX))
            listener.bind(str(self.console.args.guard_socket))
            stack.callback(self.console.args.guard_socket.unlink)
            listener.listen()
            listener.settimeout(10)
            pool=stack.enter_context(ThreadPoolExecutor(1))
            job=pool.submit(serve)
            try:
                return project_lifecycle.request(self.console,req)
            finally:
                job.result()

    def action(self,op,**options):
        plan=self.request(dict(action="lifecyclePlan",operation=op,**options))
        require(plan["operation"]==op,"different release preview")
        print("Preview",op,plan["count"],flush=True)
        if op.endswith("Inspect"):
            require(plan["count"]==0,"inspection attempted to write")
            return plan["review"]
        require(plan["count"]>0,"nothing to apply")
        result=self.request(dict(action="lifecycleApply",operation=op,approval=plan["approval"]))
        require(result.get("operation")==op and result["count"]==plan["count"]
                and result.get("updates")==plan.get("updates"),"unconfirmed "+op)
        print("Confirmed",op,result.get("review",{}).get("phase",""),flush=True)
        return result

    def enroll(self):
        r=v3_recovery.source(self.call,self.live())
        require(r==self.live() and not r["database"]["failover"].get("armed")
                and not r["identity"].get("witness"),"unexpected initial controller state")
        system=r["database"]["replication"]["identity"]["system"]
        self.identity=v3_recovery.bind(r),system
        v3_recovery.verify_writer(self.call,r,self.work,system,initialize=True)
        project_services.verify_db(self.call,r)
        print("Verified writer, immutable credentials and all synchronous streams",flush=True)

    def protect_peers(self):
        """Install the scoped Realtime policy from the actual audited K2 traffic plan."""
        root=self.read()
        r,plan,_=network_review.build(self.call,root,self.bound.server,{},
                                      dict(ingress="host",realtimePeers=True))
        policy,=[v for v in plan["batches"]["apps"] if v["metadata"]["name"]=="shop-isolate-realtime"]
        body=json.dumps(policy).encode()
        for dry in (True,False):
            require(root==self.read(),"project changed during network review")
            opts=["--dry-run=server"] if dry else []
            obj=json.loads(self.call("create",*opts,"-f","-","-o","json",body=body))
            require(obj["spec"]==policy["spec"] and all(obj["metadata"].get(k)==v for k,v in
                    policy["metadata"].items()),"changed Realtime isolation rule")
        self.policy=obj
        realtime_pair.guarded_network(self.call,r)
        print("Realtime policy installed with peer-only communication",flush=True)


    def contents(self):
        return {v["metadata"]["name"]:(v["metadata"]["uid"],v.get("data"))
                for kind in ("secrets","configmaps") for v in self.get(kind)["items"]
                if v["metadata"]["name"].startswith("shop-")}

    def policies(self):
        return {h["metadata"]["uid"]:h["spec"] for h in self.get("hpa")["items"]}

    def seed(self):
        self.sql("CREATE TABLE orders(id int primary key); GRANT SELECT ON orders TO anon; "
                 "INSERT INTO orders VALUES (1); NOTIFY pgrst,'reload schema'")
        if self.native:
            self.sql("CREATE TABLE catalog_items AS SELECT id FROM orders; GRANT SELECT ON catalog_items TO anon")
        else:
            self.sql(stage5_realtime_smoke.SEED_EVENTS)
        self.orders=1
        self.initial=self.contents()
        self.hosts=[self.get("service/shop-"+k)["spec"]["clusterIP"] for k in ("rest","functions")]
        self.scaling=self.policies()
        self.refresh_schema()
        self.check()

    def refresh_schema(self):
        # PostgREST behind the transaction pool cannot LISTEN for schema changes.
        # Refresh this disposable installation once, before the first baseline.
        obj=project_lifecycle.inventory(self.bound,self.call)[0]["rest"]
        nonce=realtime_pair.digest([self.bound.operation,project_lifecycle._pins(obj["metadata"])])
        ops=project_lifecycle._changes(obj,"restart",None,nonce)
        updated=project_lifecycle._patch(self.call,obj,ops)
        require(updated["metadata"]["uid"]==obj["metadata"]["uid"] and
                updated["metadata"]["generation"]==obj["metadata"]["generation"]+1,"unexpected REST rollout")
        self.call("rollout","status","deployment/shop-rest","--timeout=90s")

    def create_scalers(self):
        require(not self.policies(),"existing autoscalers")
        for role in project_scaling.ROLES:
            name="shop-"+role
            dep=self.get("deployment/"+name)
            obj=project_scaling._manifest(self.bound,name,dep["metadata"]["uid"],project_scaling.DEFAULT)
            self.call("create","-f","-",body=json.dumps(obj).encode())
        self.scaling=self.policies()
        require(len(self.scaling)==2,"missing coordinated HPA")

    def check(self,*,write=False):
        r=self.live()
        require(self.identity==(v3_recovery.bind(r),r["database"]["replication"]["identity"]["system"]),
                "database identity changed")
        if write:
            require(self.sql(f"INSERT INTO orders VALUES ({self.orders+1}) RETURNING id")==str(self.orders+1),
                    "write not acknowledged")
            self.orders+=1
        project_services.verify_db(self.call,r)
        for ref in r["database"]["failover"]["receiverNames"]:
            require(core_pg.sql(self.call,ref,"supabase_admin","SELECT count(*) FROM orders")==str(self.orders),
                    "standby row mismatch")
        current=self.contents()
        require(all(current.get(k)==v for k,v in self.initial.items()) and self.policies()==self.scaling,
                "credentials, configuration or HPA mutated")
        probe="""
        const [rest,fn,count]=JSON.parse(require('fs').readFileSync(0,'utf8'))
        ;(async()=>{
          const rows=await (await fetch('http://'+rest+':3000/orders?select=id&order=id')).json()
          if(rows.length!==count || !rows.every((row,i)=>row.id===i+1))throw Error('REST')
          const url='http://'+fn+':9000/customer'
          if((await fetch(url)).status!==401)throw Error('authorization')
          const response=await fetch(url,{headers:{Authorization:'Bearer '+process.env.ANON_KEY}})
          if(await response.text()!=='customer-ok')throw Error('worker')
          console.log('ok')
        })().catch(e=>console.log(e.message))
        """
        answer=self.call("exec","-i","deployment/shop-storage","-c","storage","--","node","-e",probe,
                         body=json.dumps([*self.hosts,self.orders]).encode())
        require(answer.strip()==b"ok","order or protected function failed")
        self.session=core_apps_smoke.verify(self.call,"shop-storage",self.session)
        print("Verified data and credentials, REST and protected user function, HPA, orders",self.orders,flush=True)

    def change(self,operation):
        r=self.live()
        before=self.read().get("runtimeBackups",[])
        paired=r.get("realtimePair",{}).get("phase")=="paired"
        services=operation in ("services","rollback")
        forward=operation in ("services","update")
        expected=project_services.PAIRS if services else workloads.APP_PAIRS
        readers=checkpoint.snapshot(self.path/"readers")["slots"] if self.native else {}
        result=self.action(operation)
        copies=len(r["database"]["failover"]["receiverNames"])+len(readers)
        require(result["count"]==len(expected)+(copies if services else 0),
                "unexpected release scope")
        for key,versions in expected.items():
            name=r["database"]["failover"]["primary"] if key=="postgres" else "shop-"+key
            require(project_services.image(self.get("deployment/"+name))==versions[int(forward)],"wrong "+key+" build")
        if services:
            updated=self.read()
            state=updated["runtimeRelease"]
            require(state["phase"]==("complete" if forward else "reverted") and "sending" not in state
                    and bool(result.get("realtimeMaintenance"))==paired,"incomplete service transition")
            backup=state["backup"]
            require(updated["runtimeBackups"]==[*before,backup] and backup["system"]==self.identity[1]
                    and backup["runtimePostgres"]==expected["postgres"][int(not forward)]
                    and backup["generation"]==r["database"]["failover"]["generation"]
                    and re.fullmatch("[a-f0-9]{64}",backup["sha256"]),"missing source build or backup")
            keys=[step["key"] for step in state["steps"]]
            index=keys.index("postgres")
            require(keys[index-1:index+2]==["realtime","postgres","realtime"] and
                    all(step["ack"] and not step["undo"] for step in state["steps"])
                    and {h["uid"]:h["paused"] for h in state["autoscalers"].values()}==
                    {uid:False for uid in self.scaling},"missing maintenance acknowledgement")
            for ref in r["database"]["failover"]["receiverNames"]:
                require(project_services.image(self.get("deployment/"+ref))==expected["postgres"][int(forward)],
                        "standby build mismatch")
            for ref,uid in readers.items():
                dep=self.get("deployment/"+ref)
                require(dep["metadata"]["uid"]==uid and project_services.image(dep)==expected["postgres"][int(forward)]
                        and project_services.pod(dep)["initContainers"][0]["image"]==project_services.image(dep),
                        "reader slot or build mismatch")
        if paired:
            realtime_pair.verify_active(self.call,self.live())
        self.check(write=True)


    def fail_member(self):
        r=self.live()
        proof=realtime_pair.verify_active(self.call,r)
        members=r["realtimePair"]["members"]
        require(not realtime_pair.clients(self.call,members),"unexpected active client")
        lost,=[p for p in members.values() if p["ip"]==proof["owner"]]
        obj=self.get("pod/"+lost["name"])
        require(obj["metadata"]["uid"]==lost["uid"] and self.network.startswith("sbi-v3-")
                and self.get("namespace/kube-system")["metadata"]["uid"]==self.args.authorize_cluster
                and r==self.live(),"Realtime fault target changed")
        # The fault is a single, bound test Pod. Let the Deployment recreate it.
        self.call("delete","--raw","/api/v1/namespaces/lab/pods/"+lost["name"],"-f","-",
                  body=json.dumps(dict(kind="DeleteOptions",apiVersion="v1",
                                  preconditions=project_lifecycle._pins(obj["metadata"]))).encode())
        print("Removed one isolated CDC owner by UID and resource version",flush=True)
        lab.wait(lambda:not self.call("get","pod/"+lost["name"],"--ignore-not-found","-o","name"),90)
        self.rejoin(r,lost)

    def deliver(self,ips,event):
        # Two authenticated sessions on the surviving route, then one per peer.
        # Prove real change delivery rather than inferring it from process health.
        stage5_realtime_smoke.Experiment.probe(SimpleNamespace(
            ips=ips,record=self.live(),call=self.call),self.session,event)
        require(self.sql(f"SELECT count(*) FROM public.stage5_events WHERE id={event}")=="1",
                "unexpected Realtime business event count")

    def rejoin(self,r,lost):
        require(self.live()==r and r["realtimePair"]["phase"]=="paired","different recovery baseline")
        members=r["realtimePair"]["members"]
        dep,svc,proof=realtime_pair.base_proof(self.call,r)
        state=r["realtimePair"]
        require(dep["spec"]==state["dual"] and svc["spec"]==state["route"] and proof==state["proof"]
                and realtime_pair.hba(self.call,r)==base64.b64decode(state["rules"],validate=True),
                "changed pair during failover")
        pins=realtime_pair.running_pods(self.call,r,dep)
        survivor,=[p for p in members.values() if p!=lost]
        healthy={k:p for k,p in members.items() if p==survivor}
        require(all(pins[k]==p for k,p in healthy.items()) and
                realtime_pair.endpoints(self.call,r,svc,healthy),"unreviewed endpoint during failover")
        realtime_pair.check_wal(realtime_pair.slot_sample(self.call,r,healthy,False))
        self.deliver([svc["spec"]["clusterIP"]]*2,501)
        def attached():
            rows=json.loads(self.sql(realtime_pair.SLOT_QUERY))
            if not rows:
                return False
            slots=realtime_pair.logical_slots(rows,{survivor["ip"]})
            realtime_pair.check_wal(slots)
            return slots["slots"]==2
        lab.wait(attached,90)
        healthy=realtime_pair.replacement(self.call,r,pins,r["realtimePair"])
        require(list(healthy.values())==[survivor] and realtime_pair.endpoints(self.call,r,
                self.get("service/shop-realtime"),healthy),"failover endpoint changed")
        print("Survivor owns both TLS slots. Replacement remains credential-gated.",flush=True)
        self.action("realtimeRepair")
        realtime_pair.verify_active(self.call,self.live())
        self.deliver([p["ip"] for p in self.live()["realtimePair"]["members"].values()],502)
        self.check(write=True)


    def metrics(self):
        """An additional K3s server can reconcile its bundled image after initial seeding."""
        import time
        expected="rancher/mirrored-metrics-server:v0.8.0"
        source="rancher/mirrored-metrics-server:v0.8.1"
        require(self.get("namespace/kube-system")["metadata"]["uid"]==self.args.authorize_cluster,
                "different control plane")
        dep=json.loads(self.call("get","-n","kube-system","deployment/metrics-server","-o","json"))
        m=dep["metadata"]
        app,=dep["spec"]["template"]["spec"]["containers"]
        require(app["name"]=="metrics-server" and app["image"] in (expected,source)
                and getattr(self,"metrics_uid",m["uid"])==m["uid"],"unexpected metrics service")
        self.metrics_uid=m["uid"]
        if app["image"]!=expected:
            rs=json.loads(self.call("get","-n","kube-system","replicasets","-l","k8s-app=metrics-server","-o","json"))
            require(any(any(ref["uid"]==m["uid"] and ref.get("controller") for ref in item["metadata"]["ownerReferences"])
                        and item["spec"]["template"]["spec"]["containers"][0]["image"]==expected
                        for item in rs["items"]),"original lab metrics build missing")
            path="/spec/template/spec/containers/0/image"
            ops=[dict(op="test",path="/metadata/"+k,value=m[k]) for k in ("uid","resourceVersion")]
            ops+=[dict(op="test",path=path,value=source),dict(op="replace",path=path,value=expected)]
            changed=json.loads(self.call("patch","-n","kube-system","deployment/metrics-server","--type=json",
                               "-p",json.dumps(ops),"-o","json"))
            require(changed["metadata"]["uid"]==m["uid"]
                    and changed["spec"]["template"]["spec"]["containers"][0]["image"]==expected,
                    "unexpected metrics replacement")
        self.call("rollout","status","-n","kube-system","deployment/metrics-server","--timeout=90s")
        def ready():
            try:
                nodes=json.loads(self.call("get","--raw=/apis/metrics.k8s.io/v1beta1/nodes"))["items"]
            except RuntimeError:
                return False
            return {self.args.database_node,self.args.replica_node[0]}<={x["metadata"]["name"] for x in nodes}
        lab.wait(ready,90)
        print("Real resource samples available on both data nodes",flush=True)


def evolve(call,args,journal,join):
    import starter_evolve
    from v3_isolation_smoke import DNS
    from v3_smoke import lab
    server=args.database_node
    require(re.fullmatch("sbi-v3-[0-9a-f]{8}-db",server) and
            json.loads(lab.docker("network","inspect",server[:-3]))[0]["Internal"],"wrong release lab")
    # An air-gapped K3s image can reference a different bundled CoreDNS.
    deployment=["-n","kube-system","deployment/coredns"]
    obj=json.loads(call("get",*deployment,"-o","json"))
    dns,=obj["spec"]["template"]["spec"]["containers"]
    require(dns["name"]=="coredns" and re.fullmatch(
        r"(docker.io/)?rancher/mirrored-coredns-coredns:[0-9.]+",dns["image"]),"unrecognized test DNS server")
    if dns["image"].removeprefix("docker.io/")!=DNS:
        ops=[dict(op="test",path="/metadata/"+k,value=obj["metadata"][k]) for k in ("uid","resourceVersion")]
        path="/spec/template/spec/containers/0/image"
        ops.extend([dict(op="test",path=path,value=dns["image"]),dict(op="replace",path=path,value=DNS)])
        call("patch",*deployment,"--type=json","-p",json.dumps(ops))
    call("rollout","status",*deployment,"--timeout=90s")
    join("mixed")
    require(call("get","--raw=/readyz").strip()==b"ok","control plane unavailable")
    for preview in (True,False):
        starter_evolve.start(call,journal,args.replica_node[0],None,role="mixed",preview=preview)


def exercise(call,args,path,installed):
    t=ReleaseLab(call,args,path,installed)
    t.metrics()
    t.enroll()
    t.seed()
    t.protect_peers()
    t.create_scalers()
    original=realtime_pair.hba(call,t.live())
    t.action("realtimeRegister")
    t.action("realtimePair")
    t.check()
    t.fail_member()
    for op,event in (("services",503),("rollback",504)):
        t.change(op)
        t.deliver([p["ip"] for p in t.live()["realtimePair"]["members"].values()],event)
    t.action("realtimeSingle")
    require(realtime_pair.hba(call,t.live())==original and not t.live().get("realtimePair"),
            "singleton access rules not restored")
    t.check()


def launch(prepare,*,after_install=None,application_check=None):
    import elastic_pg
    import elastic_services
    import project_services_smoke as fixture
    import v3_smoke
    from v3_isolation_smoke import DNS
    with tempfile.TemporaryDirectory() as tmp:
        fn=Path(tmp)/"customer"
        fn.mkdir()
        (fn/"index.ts").write_text('Deno.serve(() => new Response("customer-ok"))')
        with patch.object(elastic_pg,"IMAGE",fixture.OLD_PG), patch.object(
                elastic_services,"SOCIAL_AUTH",fixture.OLD_AUTH):
            options=dict(ssh_hosts={},register_images=True,functions_dir=tmp,version=lab.NEW,
                         cpu_metrics="rancher/mirrored-metrics-server:v0.8.0",
                         network_policy=True,bind_images=True)
            if application_check:
                # No release targets to import for service configuration tests.
                v3_smoke.run(prepare,evolving=True,starter=True,after_evolution=application_check,
                             enable_dns=True,extra_images=(DNS,),**options)
            elif after_install:
                # Keep this one reader registered across review, upgrade and rollback.
                v3_smoke.run(prepare,readers=1,reader_cooldown=1800,after_install=after_install,
                             extra_images=fixture.TARGET,extra_data_images=(fixture.TARGET[0],),**options)
            else:
                v3_smoke.run(prepare,evolving=True,starter=True,after_evolution=exercise,
                             enable_dns=True,extra_images=(*fixture.TARGET,DNS),**options)


if __name__=="__main__":
    launch(evolve)

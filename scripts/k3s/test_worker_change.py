"""Exercise the Worker transaction against a small in-memory double of the two-seat API."""
from contextlib import nullcontext
import copy
import os
from pathlib import Path
import sys
import socket
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import checkpoint
import installer_host as host
import installer_worker as installer
import mixed_capacity
import runtime_catalog
from test_installer_worker import OP, BINDING
import v3_joint_assets
import v3_recovery
import worker_change as change
import worker_executor as writer
import worker_guard as guard
import worker_inventory as view
import worker_ledger as ledger
import workloads


class Changes(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.files = guard.Files(OP)
        self.files.home = self.root/"receipts"
        self.files.home.mkdir(mode=0o700)
        ledger.initialize(self.files)
        self.args = SimpleNamespace(operation=OP,starter_state=self.root,project="shop")
        self.r = dict(name="shop",namespace="sbi-shop",operation=OP,
                      identity=dict(db=dict(name="node1",ip="10.1.0.1",uid="node1-uid"),
                                    replicas=[dict(name="node2",ip="10.1.0.2",uid="node2-uid")],witness=None),
                      database=dict(failover=dict(serviceUID="svc",selector={"writer":"a"})))
        self.r["identity"]["origin"] = "https://shop.example"
        self.scope = dict(protocol=2,binding=BINDING,view="filtered",manifest="kit",unitFiles={},inputs={},
                          target=dict(identity={k:self.r[k] for k in ("name","namespace","operation")},
                                      functionsUID="fn",bucket="shop",tenant="tenant",api="https://api.shop.example"))
        self.root_record = dict(evolution={"ha":self.r})
        self.event = dict(action="grant",revision=3,allow=sorted(view.WRITES),
                          budget=dict(parallelism=1,totalMs=90000,idleMs=70000),
                          gateway=dict(file=str(self.root/"gateway"),sha256=host.sha(b"gateway")))
        (self.root/"gateway").write_bytes(b"gateway")
        self.writes = []
        self.secrets = {}
        self.services = {}
        self.hpa = []
        self.bind(ledger,"trusted",side_effect=lambda p,**kw:Path(p))
        self.bind(guard,"trusted",side_effect=lambda p,**kw:Path(p))
        self.bind(guard,"project",side_effect=lambda *a,**kw:nullcontext((self.args,self.call,self.root_record,self.r)))
        self.validate = self.bind(guard,"validate",return_value=(self.call,self.root_record,self.r))
        self.bind(checkpoint,"snapshot",return_value=self.root_record)
        self.config_read=self.bind(writer.standard_config,"read",side_effect=lambda *a:dict(
            revision=max(int(d["metadata"]["annotations"].get(change.settings.REV,1)) for d in [self.dep,*self.services.values()])))
        self.bind(v3_joint_assets,"collect",side_effect=self.assets)
        self.bind(writer.standard_gateway,"upstreams",return_value=dict(auth="10.1.0.1:9999",storage="10.1.0.2:5000"))
        self.clock = 1000
        def wait(seconds):
            self.clock += seconds
        self.bind(change,"time",time=lambda:self.clock,monotonic=lambda:self.clock,sleep=wait)
        self.sample = self.bind(mixed_capacity,"sample",side_effect=lambda *_:
                                 mixed_capacity.Reading(2,.25,1536,self.clock,self.clock))
        self.pressure = [dict(type=k,status="False") for k in ("MemoryPressure","DiskPressure","PIDPressure")]
        self.probes = self.bind(change,"probes")
        pin = runtime_catalog.pin(runtime_catalog.catalog()[0],"linux/amd64",workloads.FUNCTIONS_IMAGE)
        self.image = "docker.io/supabase/edge-runtime@"+pin["manifest"]
        self.load()

    def bind(self,obj,attr,**kw):
        p = patch.object(obj,attr,**kw)
        self.addCleanup(p.stop)
        return p.start()

    def load(self,**sources):
        src = self.root/"src"
        src.mkdir(exist_ok=True)
        for name,text in sources.items():
            (src/name).mkdir()
            (src/name/"index.ts").write_text(text)
        cm,_,_,svc,dep = copy.deepcopy(workloads.render("sbi-shop","shop","shop-api",src)["items"])
        self.svc = copy.deepcopy(svc)
        self.svc["metadata"].update(annotations={change.OWNER:OP},uid="functions-svc")
        self.dep = dep
        dep["metadata"].update(uid="fn",resourceVersion="9",generation=2,
                               annotations={change.OWNER:OP,change.REVISION:"1"})
        dep["spec"]["template"]["spec"]["nodeName"] = "node1"
        dep["status"] = dict(readyReplicas=1,updatedReplicas=1,availableReplicas=1,replicas=1,observedGeneration=2)
        self.sources = {}
        self.save(cm)
        self.scope.update(writer.read_state(self.scope,self.call,self.r)[0])

    def test_functions_placement_checks_both_images_before_preparing(self):
        import runtime_image
        import worker_placement as placement
        layout=self.r["identity"]
        seats=[layout["db"],*layout["replicas"]]
        self.args.namespace=self.r["namespace"]
        self.bind(placement.balance,"_nodes")
        self.bind(placement.balance,"_endpoints",return_value=True)
        self.bind(change,"capacity_check")
        local=self.bind(runtime_image,"verify_singleton")
        tag=runtime_catalog.canonical(workloads.FUNCTIONS_IMAGE)
        native=self.image
        converted="docker.io/supabase/edge-runtime@sha256:"+"b"*64
        cached=[native,native]
        def call(verb,ref,*args,**kwargs):
            data=self.call(verb,ref,*args,**kwargs)
            if ref!="nodes":
                return data
            first,=host.decode(data)["items"]
            nodes=[first,copy.deepcopy(first)]
            for node,seat,image in zip(nodes,seats,cached):
                node["metadata"].update(name=seat["name"],uid=seat["uid"])
                node["status"]["images"]=[dict(names=[tag,image])] if image else []
            return host.encode(dict(items=nodes))
        def inspect():
            return placement.inspect(call,self.args,self.r,"functions",seats,self.dep)
        self.image=converted
        with self.assertRaisesRegex(host.Stop,"singleton-only"):
            inspect()
        local.assert_not_called()
        change.route(call,self.r,self.dep)
        local.assert_called_once()
        self.image=native
        for peer_image in (converted,None):
            cached[1]=peer_image
            with self.assertRaisesRegex(host.Stop,"node2"):
                inspect()
        cached[1]=native
        self.assertEqual(inspect()["image"],host.digest(native))
        self.assertEqual(self.writes,[])

    def test_placement_approval_and_lost_response_require_same_grant(self):
        import project_balance
        import worker_placement as placement
        layout=self.r["identity"]
        layout.update(app=layout["db"],starterRole="mixed",witness={"name":"third"})
        self.root_record["pairedController"]={"uid":"pair"}
        self.r["database"]["failover"]["primary"]="shop-pg"
        self.args.namespace=self.r["namespace"]
        self.event["permissions"]=["approved"]
        self.dep["spec"]["template"]["spec"].update(project_balance._layout(self.dep,[layout["db"]]))
        self.scope.update(writer.read_state(self.scope,self.call,self.r)[0])
        self.bind(guard,"before_write")
        self.bind(placement,"inspect",return_value=dict(service="svc",image="image"))
        self.bind(change,"budgets")
        self.bind(placement.project_scaling,"check_database")
        def place(approval=None):
            return placement.migrate(self.files,self.scope,self.event,"functions",lambda:None,approval)
        token=place()["approval"]
        self.event["revision"]+=1
        with self.assertRaises(host.Stop):
            place(token)
        self.assertEqual(self.writes,[])
        with patch.object(ledger.Ledger,"finish",side_effect=OSError("lost reply")):
            with self.assertRaises(OSError):
                place(place()["approval"])
        log=ledger.Ledger(self.files,self.scope,inspect_pending=True)
        def reconcile(event):
            return placement.verify(self.scope,self.args,self.root_record,event,log,log.pending["review"],lambda:None)
        with self.assertRaises(host.Stop):
            reconcile(dict(self.event,revision=100))
        log.finish(*reconcile(self.event))
        self.assertEqual(self.writes,["patch"])
        self.assertEqual(ledger.Ledger(self.files,self.scope).current,writer.read_state(self.scope,self.call,self.r)[0])

    def test_signed_topology_bridges_only_approved_pair(self):
        import worker_topology as bridge
        from test_realtime_pair import RealtimeTransitions
        f=RealtimeTransitions()
        f.setUp()
        self.r["identity"].update(app=self.r["identity"]["db"],starterRole="mixed",witness=dict(uid="third"))
        self.r["database"]["failover"].update(anchor=self.r["identity"]["db"],phase="watch",generation=0,
             uid="writer",receiverNames=["b"],armed=dict(floor="0/12",timeline=1,uids={"b":"peer"}))
        self.root_record.update(pairedController={"uid":"controller"})
        self.root_record["evolution"]["phase"]="complete"
        self.scope["journal"]="a"*64
        dep=dict(spec=f.single,metadata=dict(name="shop-realtime",namespace="sbi-shop",uid="registered",
                 generation=2,annotations={change.REVISION:"1",change.OWNER:OP}))
        dep["spec"]["template"]["spec"]["nodeName"]="node1"
        env=dep["spec"]["template"]["spec"]["containers"][0]["env"]
        next(e for e in env if e["name"]=="DB_HOST")["value"]="shop-pg.sbi-shop.svc.cluster.local"
        self.services["realtime"]=dep
        # Read the actual template default and override, like v3_manager_settings.snapshot.
        values={"other":"unchanged"}
        def settings(*args):
            entries=dep["spec"]["template"]["spec"]["containers"][0]["env"]
            pool=next((e["value"] for e in entries if e["name"]=="DB_POOL_SIZE"),"5")
            return dict(revision=1,values={**values,"realtime.databasePoolSize":pool})
        self.config_read.side_effect=settings
        self.scope.update(writer.read_state(self.scope,self.call,self.r)[0])
        self.event["permissions"]=view.grants("grant",self.event["allow"],self.event["budget"])
        self.assertEqual(len(self.event["permissions"]),22)
        original=copy.deepcopy(self.event)
        self.bind(bridge,"controller",return_value="controller")
        self.bind(bridge,"trusted",side_effect=lambda p,**kw:Path(p))
        self.bind(bridge,"observe_target",return_value="b"*64)
        self.bind(bridge.v3_dual,"owned",side_effect=lambda *a:copy.deepcopy(dep))
        self.bind(guard,"before_write")
        self.bind(bridge.services,"tenant",return_value=dict(id="tenant"))
        self.bind(self.files,"read_scope",return_value=self.scope)
        def run(confirm,token=None,action="pair"):
            return bridge.transition(self.files,self.scope,self.event,action,lambda:None,token,confirm)
        single=copy.deepcopy(dep["spec"])
        run(False,run(False)["approval"])
        dep["spec"]=bridge.target_spec(self.r,dep,"realtime","pair")
        dep["metadata"]["generation"]+=2
        dep["metadata"]["annotations"][change.REVISION]="2"
        self.r["realtimePair"]=dict(phase="paired",single=single,dual=copy.deepcopy(dep["spec"]))
        with patch.dict(values,other="drift"),self.assertRaises(host.Stop):
            run(True)
        pool=next(e for e in dep["spec"]["template"]["spec"]["containers"][0]["env"] if e["name"]=="DB_POOL_SIZE")
        for invalid in ("5","4"):
            with patch.dict(pool,value=invalid),self.assertRaises(host.Stop):
                run(True)
        token=run(True)["approval"]
        self.event["revision"]+=1
        with self.assertRaises(host.Stop):
            run(True,token)
        self.event["revision"]-=1
        dep["metadata"]["uid"]="foreign"
        with self.assertRaises(host.Stop):
            run(True,token)
        dep["metadata"]["uid"]="registered"
        run(True,token)
        self.assertEqual(ledger.active(self.files,self.scope)["journal"],"b"*64)
        self.assertEqual(self.event,original)
        self.assertEqual(self.scope["journal"],"a"*64)
        with self.assertRaises(FileNotFoundError):
            run(True,token)
        self.assertNotEqual(ledger.Ledger(self.files,self.scope).current["projection"],self.scope["projection"])
        self.bind(bridge,"observe_target",return_value="c"*64)
        def revert(confirm,token=None):
            return run(confirm,token,"single")
        revert(False,revert(False)["approval"])
        dep["spec"]=bridge.target_spec(self.r,dep,"realtime","single")
        dep["metadata"]["generation"]+=2
        dep["metadata"]["annotations"][change.REVISION]="3"
        del self.r["realtimePair"]
        revert(True,revert(True)["approval"])
        log=ledger.Ledger(self.files,self.scope)
        self.assertEqual((log.sequence,log.current["projection"]),(2,self.scope["projection"]))
        self.assertEqual(self.event,original)

    def test_signed_placement_preserves_authorization_and_revision(self):
        import project_balance
        import worker_placement
        layout=self.r["identity"]
        layout.update(app=layout["db"],starterRole="mixed")
        seats=[layout["db"],*layout["replicas"]]
        self.dep["spec"]["template"]["spec"].update(project_balance._layout(self.dep,seats[:1]))
        self.scope.update(writer.read_state(self.scope,self.call,self.r)[0])
        log=ledger.Ledger(self.files,self.scope)
        dep=worker_placement.proposal(self.r,self.dep,"functions",seats)["want"]
        with patch.object(change,"_host") as host_check:
            self.assertEqual(change.placement(self.call,self.r,dep),seats)
            self.assertEqual(host_check.call_count,2)
            foreign=copy.deepcopy(dep)
            foreign["metadata"]["annotations"][project_balance.MARK]=host.encode(
                [seats[0],dict(seats[1],uid="changed")]).decode()
            with self.assertRaises(host.Stop):
                change.placement(self.call,self.r,foreign)
        name,=self.sources
        cm=self.sources[name]
        review=dict(kind="placement",name="functions",head=log.head,source=name,references={},
                    grant=host.digest(self.event),revision=self.scope["revision"],seats=seats,
                    original=change.signature(self.dep),target=change.signature(dep))
        log.begin(review,ledger.approval(log.secret,review)[0])
        log.prepare(cm)
        dep["status"].update(readyReplicas=2,updatedReplicas=2,availableReplicas=2,replicas=2)
        self.dep=dep
        after=writer.read_state(self.scope,self.call,self.r)[0]
        evidence=dict(target=review["target"],grant=review["grant"],configUID=cm["metadata"]["uid"],source=host.digest(cm))
        for key in ("grant","target"):
            with self.assertRaises(host.Stop):
                log.finish(after,dict(evidence,**{key:"changed"}))
        for key in ("revision","functions"):
            with self.assertRaises(host.Stop):
                log.finish(dict(after,**{key:"changed"}),evidence)
        log.finish(after,evidence)
        self.assertEqual(ledger.Ledger(self.files,self.scope).current,after)

    def save(self,item):
        item["metadata"].update(uid="src-"+str(len(self.sources)),resourceVersion=str(10+len(self.sources)),
                                creationTimestamp="2026-12-27T01:00:00Z")
        self.sources[item["metadata"]["name"]] = item

    def assets(self,*_):
        dep = self.dep
        m = dep["metadata"]
        pod = dep["spec"]["template"]["spec"]
        source = pod["volumes"][0]["configMap"]["name"]
        history = host.decode(m["annotations"].get(change.limits.HISTORY,'{}')).get("previous",{})
        archive,_,variables = change.limits.archive(dep,"shop")
        archived = {v for group in archive["deleted"].values() for v in group}
        inputs = {"configmap/"+name:dict(uid=self.sources[name]["metadata"]["uid"],data=self.sources[name]["data"])
                  for name in {source,*history.values(),*archived}}
        for ref in variables:
            obj = self.secrets[ref]
            inputs["secret/"+ref] = dict(uid=obj["metadata"]["uid"],data=obj["data"])
        versions = {k:dict(uid=v["metadata"]["uid"],generation=v["metadata"]["generation"],
                    annotations=v["metadata"]["annotations"],template=host.digest(v["spec"]["template"]))
                    for k,v in self.services.items()}
        return dict(binding=dict(self.scope["target"]["identity"],api=self.scope["target"]["api"],
                    site=self.r["identity"]["origin"],authIP="10.1.0.1",storageIP="10.1.0.2"),inputs=inputs,
                    versions=dict(versions,functions=dict(uid=m["uid"],generation=m["generation"],annotations=m["annotations"],
                    template=host.digest(dep["spec"]["template"]))),
                    functions=dict(config=source,previous=history,template=pod,sha256=host.digest(self.sources[source]["data"])))

    def call(self,verb,ref,*args,body=None,timeout=None):
        dry = "--dry-run=server" in args
        dep = self.dep
        if verb=="create":
            item = host.decode(body)
            if item["kind"]=="Secret":
                name = item["metadata"]["name"]
                self.assertNotIn(name,self.secrets)
                if not dry:
                    self.writes.append("secret")
                    item["metadata"].update(uid="sec-"+str(len(self.secrets)),resourceVersion="7")
                    self.secrets[name] = item
                return host.encode(item)
            self.assertNotIn(item["metadata"]["name"],self.sources)
            if not dry:
                self.writes.append("create")
                self.save(item)
            return host.encode(item)
        if verb=="patch":
            role = ref.removeprefix("deployment/shop-")
            if role!="functions":
                dep = self.services[role]
            else:
                self.assertEqual(ref,"deployment/shop-functions")
            updated = copy.deepcopy(dep)
            ops = host.decode(body)
            self.assertEqual(ops[:2],[dict(op="test",path="/metadata/"+k,value=dep["metadata"][k])
                                      for k in ("uid","resourceVersion")])
            for op in ops[2:]:
                self.assertIn(op["op"],("add","replace","remove"))
                obj = updated
                parts = op["path"].split("/")[1:]
                for part in parts[:-1]:
                    obj = obj[int(part) if isinstance(obj,list) else part]
                if isinstance(obj,list):
                    if op["op"]=="remove":
                        obj.pop(int(parts[-1]))
                    elif parts[-1]=="-":
                        obj.append(op["value"])
                    else:
                        obj[int(parts[-1])] = op["value"]
                elif op["op"]=="remove":
                    del obj[parts[-1]]
                else:
                    obj[parts[-1].replace("~1","/")] = op["value"]
            m = updated["metadata"]
            m["generation"] += 1
            if not dry:
                self.writes.append("patch")
                m["resourceVersion"] = str(int(m["resourceVersion"])+1)
                if role!="functions":
                    self.services[role] = updated
                    self.rolling = updated["spec"]["template"]!=dep["spec"]["template"]
                else:
                    self.dep = updated
            return host.encode(updated)
        if verb=="rollout":
            role = args[0].removeprefix("deployment/shop-")
            if role!="functions":
                service = self.services[role]
                m = service["metadata"]
                if self.rolling:
                    m["annotations"][change.REVISION] = str(int(m["annotations"][change.REVISION])+1)
                    m["generation"] += 1
                service["status"]["observedGeneration"] = m["generation"]
                return b""
            # The controller publishes the rollout counter after the API
            # acknowledges our conditional patch.
            m = self.dep["metadata"]
            m["resourceVersion"] = str(int(m["resourceVersion"])+1)
            m["annotations"][change.REVISION] = str(int(m["annotations"][change.REVISION])+1)
            m["generation"] += 1
            self.dep["status"]["observedGeneration"] = m["generation"]
            for key in ("replicas","readyReplicas","availableReplicas","updatedReplicas"):
                self.dep["status"][key]=self.dep["spec"]["replicas"]
            return b""
        self.assertEqual(verb,"get")
        if ref.startswith("secret/"):
            obj = self.secrets.get(ref.split("/")[1])
            return host.encode(obj) if obj else b""
        if ref.startswith("configmap/"):
            obj = self.sources.get(ref.split("/")[1])
            return host.encode(obj) if obj else b""
        if ref=="deployment/shop-functions":
            return host.encode(dep)
        if ref=="service/shop-functions":
            return host.encode(self.svc)
        if ref=="service/shop-pg":
            return host.encode(dict(metadata=dict(uid="svc",annotations={change.OWNER:OP}),spec=dict(selector={"writer":"a"})))
        def child(name,uid,parent,pname,pid):
            return dict(name=name,uid=uid,namespace="sbi-shop",
                        ownerReferences=[dict(kind=parent,name=pname,uid=pid,controller=True)])
        ready = [dict(type="Ready",status="True")]
        if ref=="replicasets":
            rs = child("rs","set","Deployment","shop-functions","fn")
            rs["annotations"] = {change.REVISION:dep["metadata"]["annotations"][change.REVISION]}
            items = [dict(metadata=rs)]
        elif ref=="pods":
            items = [dict(metadata=child("pod","one","ReplicaSet","rs","set"),spec=dep["spec"]["template"]["spec"],
                          status=dict(conditions=ready,phase="Running",podIP="10.1.3.4",
                                      containerStatuses=[dict(name="functions",ready=True,imageID=self.image,containerID="containerd://"+"a"*64)]))]
        elif ref=="endpointslices.discovery.k8s.io":
            items = [dict(metadata=child("end","e","Service","shop-functions","functions-svc"),
                          endpoints=[dict(conditions=dict(ready=True),addresses=["10.1.3.4"],
                          targetRef=dict(kind="Pod",namespace="sbi-shop",uid="one"))])]
        elif ref=="nodes":
            items = [dict(metadata=dict(name="node1",uid="node1-uid",
                          labels={"kubernetes.io/os":"linux","kubernetes.io/hostname":"node1"}),
                          status=dict(conditions=ready+self.pressure,capacity=dict(cpu="2",memory="2Gi"),
                                      nodeInfo=dict(operatingSystem="linux",architecture="amd64"),addresses=[dict(type="InternalIP",address="10.1.0.1")],
                                      allocatable=dict(cpu="2",memory="2Gi",pods="100")))]
        elif ref=="horizontalpodautoscalers.autoscaling":
            items = self.hpa
        else:
            self.fail("unscoped resource "+ref)
        return host.encode(dict(items=items))

    def plan(self,kind,name,source=None,value=""):
        req = dict(binding=BINDING,actor="a"*64,action="plan",revision=self.event["revision"],
                   head=ledger.Ledger(self.files,self.scope).head,kind=kind,name=name,files=source or {},
                   value=value,approval="")
        before = self.writes[:]
        reply = self.execute(req)
        self.assertEqual(self.writes,before)
        return dict(req,action="apply",approval=reply["approval"])

    def execute(self,req):
        return writer.execute(self.files,self.scope,self.event,req,lambda:None)

    def test_large_bundles_restore_rollback_and_project_cap(self):
        self.load(orders="first")
        self.execute(self.plan("enableDispatcher","dispatcher"))
        files = {"m%d.ts"%n:"x" for n in range(64)}
        files["index.ts"] = ""
        files["index.ts"] = "<"*((256<<10)-workloads.bundle_size(files))
        for bad in [dict(files,extra="x"),dict(files,**{"extra.ts":"x","index.ts":"x"}),
                    dict(files,**{"index.ts":files["index.ts"]+"x"})]:
            with self.assertRaises(host.Stop):
                self.plan("deploy","orders",bad)
        req = self.plan("deploy","orders",files)
        self.assertLessEqual(len(host.encode(req))+1,writer.MAX_REQUEST)
        self.execute(req)
        for name in ("two","three"):
            self.execute(self.plan("deploy",name,{"index.ts":"é"*(128<<10)}))
        before = self.writes[:]
        over = dict(binding=BINDING,actor="a"*64,action="plan",revision=self.event["revision"],
                    head=ledger.Ledger(self.files,self.scope).head,kind="deploy",name="four",
                    files={"index.ts":"x"},value="",approval="")
        self.assertEqual(self.execute(over),dict(binding=BINDING,head=over["head"],action="plan",
                         kind="deploy",name="four",revision=5,projectBytes=786433,limitBytes=786432))
        with self.assertRaisesRegex(host.Stop,"project source budget"):
            self.execute(dict(over,action="apply",approval="1234567890."+"a"*64))
        with self.assertRaisesRegex(host.Stop,"stale Worker release"):
            self.execute(dict(over,head="0"*64))
        self.plan("deploy","two",{"index.ts":"a"*(256<<10)})
        self.assertEqual(before,self.writes)
        v3_joint_assets.materialize(self.root,self.assets())
        self.assertEqual((self.root/"functions/orders/index.ts").read_text(),files["index.ts"])
        self.execute(self.plan("rollback","orders"))
        self.assertEqual(view.inventory(self.call,self.scope["target"],True)[0][0]["current"]["sha256"],
                         host.digest({"index.ts":"first"}))

    def test_deploy_update_rollback_and_settings(self):
        self.load(orders="first",billing="keep")
        original = copy.deepcopy(self.dep["spec"])
        new = {"index.ts":"second","helper.ts":"export const label = '订单'"}
        req = self.plan("deploy","orders",new)
        self.assertTrue(self.execute(req)["verified"])
        with self.assertRaises(host.Stop):
            self.execute(req)
        self.assertEqual(self.writes,["create","patch"])
        self.execute(self.plan("configure","memoryLimitMb",value="144"))
        self.execute(self.plan("configure","workerTimeoutMs",value="45000"))
        self.execute(self.plan("settingsRollback","memoryLimitMb"))
        self.assertEqual(view.dispatcher(self.dep)["values"],{"workerTimeoutMs":"45000"})
        assets = self.assets()
        v3_joint_assets.materialize(self.root,assets)
        self.assertEqual((self.root/"functions/billing/index.ts").read_text(),"keep")
        self.assertEqual((self.root/"functions/orders/helper.ts").read_text(),new["helper.ts"])
        self.execute(self.plan("rollback","orders"))
        self.execute(self.plan("settingsRollback","workerTimeoutMs"))
        self.assertEqual(self.dep["spec"],original)
        rows,_,_ = view.inventory(self.call,self.scope["target"],True)
        self.assertEqual(rows[1]["previous"]["sha256"],host.digest(new))
        self.assertEqual(ledger.Ledger(self.files,self.scope).current["revision"],7)
        self.assertNotIn("second",str([p.read_text() for p in (self.files.home/"changes").iterdir()]))

    def test_shared_variable_secret_pins_and_dispatcher(self):
        self.load(orders="source")
        initial = self.assets()["functions"]["config"]
        with self.assertRaises(host.Stop):
            self.plan("setVariable","APP_TOKEN",value="demo-credential-one")
        self.execute(self.plan("enableDispatcher","dispatcher"))
        for key in ("SUPABASE_URL","HA_EDGE_JWT_SECRET","SBI_WV_OTHER","LD_PRELOAD","postgres"):
            with self.assertRaises(host.Stop):
                self.plan("setVariable",key,value="forbidden")
        req = self.plan("setVariable","APP_TOKEN",value="demo-credential-one")
        with self.assertRaises(host.Stop):
            self.execute(dict(req,value="substituted"))
        self.assertFalse(self.secrets)
        out = self.execute(req)
        first = next(iter(self.secrets))
        self.assertEqual(out["after"],"present")
        self.assertNotIn("demo-credential",str(out))
        with self.assertRaises(host.Stop):
            self.plan("restoreDispatcher","dispatcher")
        self.execute(self.plan("setVariable","APP_TOKEN",value="demo-credential-two"))
        self.execute(self.plan("rollbackVariable","APP_TOKEN"))
        _,active,_ = change.limits.archive(self.dep,"shop")
        self.assertEqual(active,{"APP_TOKEN":first})
        undo = self.plan("removeVariable","APP_TOKEN")
        self.secrets[first]["metadata"]["uid"] = "foreign"
        with self.assertRaises(host.Stop):
            self.execute(undo)
        self.secrets[first]["metadata"]["uid"] = "sec-0"
        self.execute(undo)
        self.assertFalse(change.limits.archive(self.dep,"shop")[1])
        self.execute(self.plan("restoreDispatcher","dispatcher"))
        self.assertEqual(self.assets()["functions"]["config"],initial)
        receipts = str([p.read_text() for p in (self.files.home/"changes").iterdir()])
        self.assertNotIn("demo-credential",receipts)
        for secret in self.secrets.values():
            self.assertNotIn(secret["data"]["value"],receipts)

    def test_delete_restore_and_scoped_invocations(self):
        import v3_function_logs
        self.load(orders="first",billing="keep")
        self.execute(self.plan("deploy","orders",{"index.ts":"replacement"}))
        self.execute(self.plan("enableDispatcher","dispatcher"))
        snapshot = self.assets()["functions"]
        self.event.update(allow=["delete"],budget=None)
        self.execute(self.plan("delete","orders"))
        with self.assertRaises(host.Stop):
            self.plan("restore","orders")
        self.event.update(allow=["deploy","restore"])
        with self.assertRaises(host.Stop):
            self.plan("deploy","orders",{"index.ts":"conflict"})
        self.execute(self.plan("restore","orders"))
        self.assertEqual(self.assets()["functions"],snapshot)
        req = dict(binding=BINDING,actor="a"*64,action="plan",revision=3,head=ledger.Ledger(self.files,self.scope).head,
                   kind="logs",name="orders",files={},value="",approval="")
        with self.assertRaises(host.Stop):
            self.execute(req)
        self.event.update(allow=["logs"])
        when = "2026-12-27T05:00:00.000000000Z"
        stub = self.bind(v3_function_logs,"_records",return_value=[
            dict(timestamp=when,id="private",message="orders · HTTP 201",raw="private text")])
        rows = self.execute(req)
        self.assertEqual(rows["logs"],[dict(at=when,status=201)])
        self.assertEqual(stub.call_args.args[-1],{"orders"})
        self.assertNotIn("private",str(rows))
        with self.assertRaises(host.Stop):
            self.plan("delete","billing")

    def test_compact_handoff_counts_active_reservations_but_cannot_approve_rollout(self):
        import project_balance
        import worker_services
        layout=self.r["identity"]
        layout.update(starterRole="mixed",app=layout["db"],compactMixed=True)
        seats=[layout["db"],*layout["replicas"]]
        self.dep["metadata"]["annotations"][project_balance.MARK]=host.encode(seats).decode()
        spec=self.dep["spec"]
        spec["replicas"]=2
        pod=spec["template"]["spec"]
        del pod["nodeName"]
        pod.update(project_balance._layout(self.dep,seats))
        self.dep["status"].update(replicas=2,readyReplicas=2,updatedReplicas=2,availableReplicas=2)
        free=632
        allocated="784Mi"
        def call(verb,ref,*args,**kw):
            raw=self.call(verb,ref,*args,**kw)
            if ref=="nodes":
                first,=host.decode(raw)["items"]
                second=copy.deepcopy(first)
                second["metadata"].update(name="node2",uid="node2-uid")
                second["metadata"]["labels"]["kubernetes.io/hostname"]="node2"
                second["status"]["addresses"][0]["address"]="10.1.0.2"
                second["status"]["allocatable"]["memory"]="1141348Ki"
                return host.encode(dict(items=[first,second]))
            if ref=="pods" and "--all-namespaces" in args:
                items=host.decode(raw)["items"]
                items.append(dict(status=dict(phase="Running"),
                                  spec=dict(containers=[dict(resources=dict(requests=dict(memory=allocated)))])))
                return host.encode(dict(items=items))
            return raw
        # Use the real two-host admission logic with independent, deterministic clocks.
        import threading
        clock=threading.local()
        def now():
            return getattr(clock,"t",1000)
        change.time.time=change.time.monotonic=now
        change.time.sleep=lambda dt:setattr(clock,"t",now()+dt)
        self.sample.side_effect=lambda *_:mixed_capacity.Reading(2,.3,free,now(),now())
        self.bind(guard,"project",side_effect=lambda *a,**kw:nullcontext((self.args,call,self.root_record,self.r)))
        self.bind(change,"route",return_value="route")
        self.bind(worker_services,"describe",return_value={})
        current=dict(writer.read_state(self.scope,call,self.r)[0],head="verified")
        def check(**kwargs):
            return writer.check_grant(self.scope,current,None,["deploy"],**kwargs)
        self.assertTrue(check(retained=True))
        with self.assertRaisesRegex(host.Stop,"640 MiB"):
            check()
        free=384
        self.assertTrue(check(retained=True))
        free=383
        with self.assertRaisesRegex(host.Stop,"384 MiB"):
            check(retained=True)
        free=900
        with self.assertRaisesRegex(host.Stop,"schedulable memory"):
            change.capacity_check(call,self.r,self.dep,self.dep)
        with patch.dict(layout,compactMixed=False),self.assertRaisesRegex(host.Stop,"schedulable memory"):
            check(retained=True)
        allocated="900Mi"
        with self.assertRaisesRegex(host.Stop,"schedulable memory"):
            check(retained=True)
        self.assertEqual(self.writes,[])

    def test_surge_both_distinct_samples_must_pass_without_retry(self):
        first = mixed_capacity.Reading(2,1.5,640,1020,1020)
        last = first._replace(cpu_time=1030,memory_time=1030)
        for values,error in (
            ([first._replace(used=1.662045824,free=1314),last],"75 percent"),
            ([first,last._replace(used=1.500000001)],"75 percent"),
            ([first._replace(free=639),last],"639 MiB"),
            ([first,last._replace(free=639)],"639 MiB"),
            ([first._replace(cpu_time=999)],"post-verification"),
            ([first,last._replace(cpu_time=1023)],"post-verification"),
            ([first,first],"repeated"),([first,first._replace(cpu_time=1021,memory_time=1019)],"regressing")):
            with self.subTest(error=error):
                self.clock = 1000
                self.sample.reset_mock()
                self.sample.side_effect = values
                with self.assertRaisesRegex(host.Stop,error):
                    self.plan("deploy","orders",{"index.ts":"test"})
                self.assertEqual(self.sample.call_count,1 if values[0]!=first else 2)
        self.clock = 1000
        self.sample.side_effect = [first,last]
        self.plan("deploy","orders",{"index.ts":"test"})
        self.assertEqual(self.writes,[])
        change._headroom(first,.3,640)
        with self.assertRaisesRegex(host.Stop,"90 percent"):
            change._headroom(first,.301,640)

    def test_surge_abort_on_host_replacement_or_reserved_capacity(self):
        for key,value,why in (("uid","changed","unavailable surge host"),
                              ("pods","1","slots exhausted"),("cpu","150m","schedulable cpu"),
                              ("memory","511Mi","schedulable memory")):
            def changed(verb,ref,*args,**kwargs):
                raw=self.call(verb,ref,*args,**kwargs)
                if ref!="nodes":
                    return raw
                nodes=host.decode(raw)
                node=nodes["items"][0]
                if key=="uid":
                    if self.sample.call_count:
                        node["metadata"]["uid"]=value
                else:
                    node["status"]["allocatable"][key]=value
                return host.encode(nodes)
            self.sample.reset_mock()
            with self.subTest(key=key),self.assertRaisesRegex(host.Stop,why):
                change.capacity_check(changed,self.r,self.dep,self.dep)
        self.assertEqual(self.writes,[])

    def test_surge_resamples_identity_and_ownership_without_writes(self):
        def mutate(kind):
            def read(*_):
                if kind=="pressure":
                    self.pressure[0]["status"]="True"
                elif kind=="hpa":
                    self.hpa=[dict(spec=dict(scaleTargetRef=dict(name="shop-functions")))]
                elif kind=="revision":
                    self.dep["metadata"]["resourceVersion"]="200"
                return mixed_capacity.Reading(2,.1,768,self.clock,self.clock)
            return read
        for kind,error in (("pressure","MemoryPressure"),("hpa","owned by HPA"),("revision","deployment changed")):
            self.pressure[0]["status"]="False"
            self.hpa=[]
            self.sample.side_effect=mutate(kind)
            with self.assertRaisesRegex(host.Stop,error):
                self.plan("deploy","orders",{"index.ts":"test"})
        self.assertEqual(self.writes,[])

    def test_unbound_edge_image_stops_before_write(self):
        self.image = "docker.io/foreign/edge-runtime@sha256:"+"a"*64
        with self.assertRaises((ValueError,host.Stop)):
            change.route(self.call,self.r,self.dep)
        self.assertEqual(self.writes,[])

    def prepare_services(self):
        import worker_services as services
        self.services = {}
        for role in ("auth","storage","realtime"):
            dep = copy.deepcopy(self.dep)
            dep["metadata"].update(name="shop-"+role,uid="uid-"+role)
            dep["spec"]["strategy"] = dict(type="Recreate")
            env = [dict(name="KEEP",value="unchanged")]
            if role=="storage":
                env.append(dict(name="FILE_SIZE_LIMIT",value="52428800"))
            dep["spec"]["template"]["spec"]["containers"]=[dict(name=role,env=env)]
            self.services[role] = dep
        self.scope.update(writer.read_state(self.scope,self.call,self.r)[0])
        def route(call,r,dep,port=9000):
            return dict(service="svc",image="pinned",pods=host.digest(dep["spec"]["template"]))
        self.bind(services,"deployment",side_effect=lambda c,r,role:copy.deepcopy(self.services[role]))
        self.bind(change,"route",side_effect=route)
        self.bind(services,"writer_check")
        self.bind(services.v3_recovery,"verify_bound_writer",return_value="SELECT true AS accepted;")
        self.bind(services.v3_dual,"_healthy")
        self.bind(services,"drain",return_value=dict(node="node1",writer="uid",pod="pod"))
        self.event.update(allow=["auth.emailRate","serviceRollback","storage.fileLimit"],budget=None)
        return services

    def test_dual_service_receipts_keep_strategy_and_reject_second_seat_change(self):
        services=self.prepare_services()
        strategy=dict(type="RollingUpdate",rollingUpdate=dict(maxSurge=0,maxUnavailable=1))
        for role in ("auth","storage"):
            spec=self.services[role]["spec"]
            spec.update(replicas=2,strategy=strategy)
            spec["template"]["spec"].pop("nodeName")
        self.scope.update(writer.read_state(self.scope,self.call,self.r)[0])
        baseline=copy.deepcopy(self.services)
        for name,value in (("auth.emailRate","17"),("storage.fileLimit","24")):
            role=name.split(".")[0]
            services.drain.return_value=dict(node=["a","b"],writer="uid",pod=["first","second"])
            req=self.plan("service",name,value=value)
            before=self.writes[:]
            services.drain.return_value["pod"][1]="replaced"
            with self.assertRaises(host.Stop):
                self.execute(req)
            self.assertEqual(before,self.writes)
            services.drain.return_value["pod"][1]="second"
            self.execute(self.plan("service",name,value=value))
            self.assertEqual(self.services[role]["spec"]["strategy"],strategy)
            self.execute(self.plan("serviceRollback",name))
            self.assertEqual(self.services[role]["spec"],baseline[role]["spec"])
            self.assertEqual(ledger.Ledger(self.files,self.scope).current["functions"],self.scope["functions"])

    def test_single_service_surge_rollback_and_conflicts(self):
        self.prepare_services()
        original = copy.deepcopy(self.services)
        for name,value in (("auth.emailRate","4"),("storage.fileLimit","24")):
            role = name.split(".")[0]
            req = self.plan("service",name,value=value)
            m = self.services[role]["metadata"]
            m["resourceVersion"] = "11"
            before = self.writes[:]
            with self.assertRaises(host.Stop):
                self.execute(req)
            self.assertEqual(self.writes,before)
            self.execute(self.plan("service",name,value=value))
            self.assertEqual(self.services[role]["spec"]["strategy"],dict(type="Recreate"))
            self.assertEqual(self.execute(self.plan("serviceRollback",name))["before"],value)
            self.assertEqual(self.services[role]["spec"],original[role]["spec"])
        self.assertEqual(self.services["realtime"],original["realtime"])
        self.assertEqual(self.writes,["patch"]*8)
        for name,value in (("auth.rateLimits.tokenRefresh","200"),("auth.signup","1"),
                           ("storage.fileLimit","51"),("storage.fileLimit","-1"),("realtime.maxConcurrentUsers","80")):
            with self.assertRaises(host.Stop):
                self.plan("service",name,value=value)

    def realtime(self):
        self.scope["realtimeRecovery"] = 1
        svc = self.prepare_services()
        self.event.update(allow=[svc.RT,"serviceRollback"])
        row = dict(id="a"*8+"-1234-1234-1234-"+"f"*12,version="8",fingerprint="a"*64,value="200")
        self.bind(svc.realtime_pair,"pods",return_value={"node1":{"name":"rt","uid":"bound"}})
        for name in ("endpoints","owned","check_wal","slot_sample"):
            self.bind(svc.realtime_pair,name)
        self.bind(svc,"cache",return_value="200")
        seed = dict(attributes="c"*64,extension="c"*8+"-1234-1234-1234-"+"d"*12,version="7",
                    default="200",binding="d"*64,boot="a"*64,start=100,created=101)
        self.bind(svc.recovery,"proof",side_effect=lambda *a,**kw:dict(seed))
        self.bind(svc.v3_apps,"wait_tenant")
        clients = self.bind(svc.realtime_pair,"clients",return_value=10)
        def sql(call,r,query):
            if "UPDATE _realtime.tenants" in query:
                self.assertIn("SELECT true AS accepted\n        \\gset\n        \\if :accepted",query)
                self.assertIn("xmin::text='"+row["version"]+"'",query)
                self.assertIn("id='"+row["id"]+"'",query)
                self.assertIn("e.xmin::text='"+seed["version"]+"'",query)
                self.assertIn("e.id::text='"+seed["extension"]+"'",query)
                self.assertIn("LOCK TABLE _realtime.extensions IN SHARE MODE NOWAIT",query)
                row.update(value="100" if row["value"]=="200" else "200",version=str(int(row["version"])+1))
                return row["id"]
            return host.encode([row[k] for k in ("id","version","value","fingerprint")])
        self.bind(svc.realtime_pair,"sql",side_effect=sql)
        return svc,row,seed,clients

    def test_realtime_changed_endpoint_blocks_before_cache_or_write(self):
        svc,_,_,_ = self.realtime()
        svc.realtime_pair.endpoints.return_value = False
        with self.assertRaisesRegex(host.Stop,"endpoints"):
            self.plan("service",svc.RT,value="100")
        svc.cache.assert_not_called()
        self.assertEqual(self.writes,[])

    def test_realtime_cas_and_tenant_replacement(self):
        svc,row,_,clients = self.realtime()
        original = copy.deepcopy(self.services["realtime"]["spec"])
        clients.return_value = 180
        with self.assertRaises(host.Stop):
            self.plan("service",svc.RT,value="100")
        clients.return_value = 10
        first = self.plan("service",svc.RT,value="100")
        row["version"] = "9"
        with self.assertRaises(host.Stop):
            self.execute(first)
        self.assertEqual(self.writes,[])
        self.execute(self.plan("service",svc.RT,value="100"))
        self.assertEqual(row["value"],"100")
        self.execute(self.plan("serviceRollback",svc.RT))
        self.assertEqual(row["value"],"200")
        self.assertEqual(self.services["realtime"]["spec"],original)
        row["id"] = "b"+row["id"][1:]
        with self.assertRaises(host.Stop):
            self.plan("service",svc.RT,value="100")
        self.assertEqual(self.writes,["patch","patch"])

    def test_realtime_startup_evidence(self):
        import worker_realtime as recovery
        line = b"2026-12-27T09:33:36.827463208Z 09:33:36.827 [info] Tenant set-up successfully\n"
        t = recovery.timestamp("2026-12-27T09:33:36Z")
        evidence = dict(created=t-10,modified=t-3)
        recovery.startup(line,t-20,evidence)
        for raw,start,modified in ((b"",t-20,t-3),(line*2,t-20,t-3),
                                   (line.replace(b"[info]",b"[info] user:"),t-20,t-3),
                                   (line,t-181,t-3),(line,t-9,t-3),(line,t-20,t+1)):
            with self.assertRaises(host.Stop):
                recovery.startup(raw,start,dict(evidence,modified=modified))

    def test_realtime_seed_authority_conflicts_history_and_rollback(self):
        svc,row,seed,clients = self.realtime()
        def restore(**kw):
            log = ledger.Ledger(self.files,self.scope)
            if kw.get("automatic"):
                kw.setdefault("expected_boot",seed["boot"])
            return svc.recovery.recover(self.files,self.scope,self.event,log,lambda:None,**kw)
        with self.assertRaises(host.Stop):
            self.plan("recoverRealtime",svc.RT,value="100")
        with self.assertRaises(host.Stop):
            restore()
        self.execute(self.plan("service",svc.RT,value="100"))
        self.assertEqual(restore()["state"],"current")
        # A valid field grant alone does not allow automatic recovery.
        with self.assertRaises(host.Stop):
            restore(automatic=True)
        row.update(value="200",version="11")
        with self.assertRaises(host.Stop):
            restore()
        row.update(id="b"+row["id"][1:],fingerprint="e"*64)
        old = dict(seed)
        now = ledger.Ledger(self.files,self.scope).realtime_at
        seed.update(boot="b"*64,start=now+1,created=now+2,extension="e"+old["extension"][1:],version="10")
        for field in ("attributes","binding","default","boot","start","created","extension"):
            current = seed[field]
            seed[field] = "f"*64 if field in ("attributes","binding") else "300" if field=="default" else old[field]
            with self.subTest(field=field), self.assertRaises(host.Stop):
                restore()
            seed[field] = current
        clients.return_value = 100
        with self.assertRaises(host.Stop):
            restore()
        clients.return_value = 2
        plan = restore()
        self.assertEqual((plan["before"],plan["after"]),("200","100"))
        self.assertEqual(self.writes,["patch"])
        row["version"] = "12"
        with self.assertRaises(host.Stop):
            restore(approval=plan["approval"])
        self.assertEqual(self.writes,["patch"])
        self.assertTrue(restore(approval=restore()["approval"])["verified"])
        self.assertEqual(row["value"],"100")
        self.event["allow"].insert(1,"realtimeRecover")
        self.assertEqual(restore()["state"],"current")
        self.execute(self.plan("serviceRollback",svc.RT))
        self.assertEqual(row["value"],"200")
        # Approved default already matches. Only rebind the signed identity,
        # preserving the rollback target without a gratuitous SQL write.
        row.update(id="c"+row["id"][1:],fingerprint="f"*64,version="16")
        seed.update(boot="c"*64,start=now+10,created=now+11,extension="f"+old["extension"][1:],version="15")
        with self.assertRaises(host.Stop):
            restore(automatic=True,expected_boot="d"*64)
        self.assertTrue(restore(automatic=True)["verified"])
        self.assertEqual(row["version"],"16")
        self.assertEqual(self.writes,["patch"]*4)
        self.assertEqual(self.execute(self.plan("serviceRollback",svc.RT))["after"],"100")
        seed["version"] = "17"
        with self.assertRaises(host.Stop):
            self.plan("serviceRollback",svc.RT)

    def test_undo_only_last_first_release(self):
        before = copy.deepcopy(self.dep["spec"])
        self.execute(self.plan("deploy","orders",{"index.ts":"first"}))
        req = self.plan("undoFirstDeploy","orders")
        self.event["allow"].remove("undoFirstDeploy")
        with self.assertRaises(host.Stop):
            self.execute(req)
        self.event["allow"].append("undoFirstDeploy")
        self.event["allow"].sort()
        self.execute(req)
        self.assertEqual(before,self.dep["spec"])
        self.assertEqual(len(self.sources),2)
        self.assertIsNone(ledger.Ledger(self.files,self.scope).first_deploy())

    def test_changed_approvals_resources_and_permissions_stop_before_write(self):
        req = self.plan("deploy","orders",{"index.ts":"test"})
        for changes in (dict(actor="b"*64),dict(name="payments"),dict(files={"index.ts":"changed"}),
                        dict(revision=4),dict(extra="patch"),dict(name="bgsgs"),dict(approval="1000000000."+"1"*64)):
            with self.assertRaises(host.Stop):
                self.execute(dict(req,**changes))
        for obj,key,value in ((self.event,"action","revoke"),(self.event,"allow",["rollback"]),
                              (self.dep["metadata"],"uid","foreign"),(self.dep["metadata"],"resourceVersion","22"),
                              (self.svc["metadata"],"uid","foreign")):
            with patch.dict(obj,{key:value}),self.assertRaises(host.Stop):
                self.execute(req)
        self.hpa = [dict(spec=dict(scaleTargetRef=dict(name="shop-functions")))]
        with self.assertRaises(host.Stop):
            self.execute(req)
        self.hpa = []
        with self.assertRaises(ValueError):
            self.plan("configure","memoryLimitMb",value="161")
        with self.assertRaises(host.Stop):
            self.plan("configure","workerTimeoutMs",value="61000")
        self.validate.side_effect = host.Stop("database identity")
        with self.assertRaises(host.Stop):
            self.execute(req)
        self.assertEqual(self.writes,[])

    def test_host_grant_is_scoped_and_gateway_drift_does_not_block_withdrawal(self):
        f = self.files
        f.scope,f.current = f.home/"scope.json",f.home/"current.json"
        self.scope.update(kit=str(guard.HERE.parents[1]),machine="machine")
        pin = host.digest(self.scope)
        host.publish(f.scope,host.encode(self.scope))
        host.publish(f.home/"ready",pin.encode())
        host.publish(f.home/"activation.json",host.encode(dict(scope=pin,identity="e"*64,
            active=dict(services={installer.MANAGER:"a"*32}))))
        self.bind(installer,"trusted",side_effect=lambda p,**kw:Path(p))
        self.bind(guard,"file_sha",side_effect=lambda p:"machine" if p==Path("/etc/machine-id") else host.file_sha(p))
        self.bind(f,"verify_files")
        self.bind(installer,"manager_peer",return_value=("2",55,"a"*32))
        self.bind(installer,"observe",return_value=[])
        installer.record(f,pin,None,installer.plan("install",OP,pin,{},None))
        def run(action,token=None):
            if action=="grant":
                return installer.authorize(f,"kit",action,token,["memoryLimitMb"],self.event["budget"],self.event["gateway"])
            return installer.authorize(f,"kit",action,token)
        with self.assertRaises(host.Stop):
            run("grant")
        run("versions",run("versions")["approval"])
        approval = run("grant")["approval"]
        with self.assertRaises(host.Stop):
            installer.authorize(f,"kit","grant",approval,["deploy"])
        granted = run("grant",approval)
        self.assertTrue(granted["runtimeWrite"])
        self.assertFalse(granted["functionWrite"])
        (self.root/"gateway").write_bytes(b"drift")
        with self.assertRaises(host.Stop):
            run("status")
        self.assertEqual(run("revoke",run("revoke")["approval"])["permissions"],[])
        self.assertEqual(self.writes,[])

    def test_uncertain_result_requires_exact_non_mutating_reconciliation(self):
        req = self.plan("deploy","orders",{"index.ts":"first"})
        self.probes.side_effect = [None,None,host.Stop("verification offline")]
        with self.assertRaises(host.Stop):
            self.execute(req)
        with self.assertRaises(host.Stop):
            ledger.Ledger(self.files,self.scope)
        self.probes.side_effect = None
        f = self.files
        with patch.dict(self.scope,manifest="foreign"),self.assertRaises(host.Stop):
            ledger.Ledger(f,self.scope,inspect_pending=True)
        log = ledger.Ledger(f,self.scope,inspect_pending=True)
        review = log.pending["review"]
        with patch.dict(self.dep["metadata"],uid="foreign"),self.assertRaises(host.Stop):
            writer.verify_result(self.scope,self.args,review,log.saved,lambda:None)
        self.bind(installer,"trusted",side_effect=lambda p,**kw:Path(p))
        self.bind(installer,"manager_peer",return_value=("1",123,"current"))
        f.scope = f.home/"scope.json"
        f.scope.write_bytes(host.encode(self.scope))
        self.bind(f,"read_scope",return_value=self.scope)
        self.bind(f,"access",return_value=dict(action="revoke",revision=4))
        self.bind(f,"confirmed",return_value=dict(active=dict(services={installer.MANAGER:"current"})))
        self.bind(f,"verify_files")
        token = installer.reconcile(f,"kit",None)["approval"]
        self.assertTrue(installer.reconcile(f,"kit",token)["verified"])
        self.assertEqual(ledger.Ledger(f,self.scope).current["revision"],2)
        self.assertEqual(self.writes,["create","patch"])
        (f.home/"changes"/"1.verified").write_text('{"record":{},"mac":"invalid"}')
        with self.assertRaises(host.Stop):
            ledger.Ledger(f,self.scope)

    def test_exclusive_backup_and_release_leases(self):
        path = self.root/"repository"
        with v3_recovery.lock(path),self.assertRaises(BlockingIOError),ledger.project_lock(path):
            self.fail("overlapping recovery")
        with checkpoint.locked(path),self.assertRaises(BlockingIOError),ledger.project_lock(path):
            self.fail("overlapping runtime update")

    @unittest.skipUnless(sys.platform=="linux" and os.geteuid()==0,"isolated Linux process check")
    def test_linux_writer_decoder_privilege_drop_and_closed_schema(self):
        import pwd
        f = self.files
        self.bind(f,"read_scope",return_value=self.scope)
        self.bind(f,"access",return_value=self.event)
        self.bind(f,"confirmed",return_value=dict(active=dict(services={installer.MANAGER:"current"})))
        self.bind(f,"verify_files")
        self.bind(guard,"manager_peer",return_value=("1",1,"current"))
        self.bind(writer.pwd,"getpwnam",return_value=pwd.getpwnam("nobody"))
        req = self.plan("deploy","orders",{"index.ts":"test"})
        for extra in ({"patch":[]},{}):
            a,b = socket.socketpair()
            with a,b:
                b.settimeout(3)
                b.sendall(host.encode(dict(req,**extra))+b"\n")
                if extra:
                    with self.assertRaises(subprocess.CalledProcessError):
                        writer.handle(f,"pin",a)
                    self.assertEqual(self.writes,[])
                else:
                    writer.handle(f,"pin",a)
                    self.assertTrue(host.decode(b.recv(4096))["verified"])


if __name__=="__main__":
    unittest.main()

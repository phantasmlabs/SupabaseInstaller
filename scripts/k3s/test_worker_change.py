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
        self.hpa = []
        self.bind(ledger,"trusted",side_effect=lambda p,**kw:Path(p))
        self.bind(guard,"trusted",side_effect=lambda p,**kw:Path(p))
        self.bind(guard,"project",side_effect=lambda *a,**kw:nullcontext((self.args,self.call,self.root_record,self.r)))
        self.validate = self.bind(guard,"validate",return_value=(self.call,self.root_record,self.r))
        self.bind(checkpoint,"snapshot",return_value=self.root_record)
        self.bind(writer.standard_config,"read",side_effect=lambda *a:dict(
            revision=int(self.dep["metadata"]["annotations"].get(change.settings.REV,1))))
        self.bind(v3_joint_assets,"collect",side_effect=self.assets)
        self.bind(writer.standard_gateway,"upstreams",return_value=dict(auth="10.1.0.1:9999",storage="10.1.0.2:5000"))
        self.bind(mixed_capacity,"read",return_value=(2,.25,1536))
        self.probes = self.bind(change,"probes")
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
        inputs = {"configmap/"+name:dict(uid=self.sources[name]["metadata"]["uid"],data=self.sources[name]["data"])
                  for name in {source,*history.values()}}
        return dict(binding=dict(self.scope["target"]["identity"],api=self.scope["target"]["api"],
                    site=self.r["identity"]["origin"],authIP="10.1.0.1",storageIP="10.1.0.2"),inputs=inputs,
                    versions=dict(functions=dict(uid=m["uid"],generation=m["generation"],annotations=m["annotations"])),
                    functions=dict(config=source,previous=history,template=pod,sha256=host.digest(self.sources[source]["data"])))

    def call(self,verb,ref,*args,body=None,timeout=None):
        dry = "--dry-run=server" in args
        dep = self.dep
        if verb=="create":
            item = host.decode(body)
            self.assertNotIn(item["metadata"]["name"],self.sources)
            if not dry:
                self.writes.append("create")
                self.save(item)
            return host.encode(item)
        if verb=="patch":
            self.assertEqual(ref,"deployment/shop-functions")
            updated = copy.deepcopy(dep)
            ops = host.decode(body)
            self.assertEqual(ops[:2],[dict(op="test",path="/metadata/"+k,value=dep["metadata"][k])
                                      for k in ("uid","resourceVersion")])
            for op in ops[2:]:
                self.assertIn(op["op"],("add","replace"))
                obj = updated
                parts = op["path"].split("/")[1:]
                for part in parts[:-1]:
                    obj = obj[int(part) if isinstance(obj,list) else part]
                obj[parts[-1].replace("~1","/")] = op["value"]
            m = updated["metadata"]
            m["generation"] += 1
            if not dry:
                self.writes.append("patch")
                m["resourceVersion"] = str(int(m["resourceVersion"])+1)
                self.dep = updated
            return host.encode(updated)
        if verb=="rollout":
            # The controller publishes the rollout counter after the API
            # acknowledges our conditional patch.
            m = self.dep["metadata"]
            m["resourceVersion"] = str(int(m["resourceVersion"])+1)
            m["annotations"][change.REVISION] = str(int(m["annotations"][change.REVISION])+1)
            m["generation"] += 1
            self.dep["status"]["observedGeneration"] = m["generation"]
            return b""
        self.assertEqual(verb,"get")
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
                                      containerStatuses=[dict(ready=True,imageID="sha256:fixture")]))]
        elif ref=="endpointslices.discovery.k8s.io":
            items = [dict(metadata=child("end","e","Service","shop-functions","functions-svc"),
                          endpoints=[dict(conditions=dict(ready=True),addresses=["10.1.3.4"],
                          targetRef=dict(kind="Pod",namespace="sbi-shop",uid="one"))])]
        elif ref=="nodes":
            items = [dict(metadata=dict(name="node1",uid="node1-uid",
                          labels={"kubernetes.io/os":"linux","kubernetes.io/hostname":"node1"}),
                          status=dict(conditions=ready,addresses=[dict(type="InternalIP",address="10.1.0.1")],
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

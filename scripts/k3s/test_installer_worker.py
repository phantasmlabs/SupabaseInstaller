"""Focused enrollment/withdrawal, actual immutable bundles and Linux Worker handoff."""
from contextlib import ExitStack, nullcontext
from pathlib import Path
import os
import socket
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_host as host
import installer_worker as installer
import project_worker
import worker_guard as guard
import worker_inventory as view
import workloads

OP = "b"*32
BINDING = dict(application="shop",namespace="sbi-shop",project="ha.k3s-"+OP,cluster="cluster")


class Worker(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.target = dict(identity=dict(name="shop",namespace="sbi-shop",operation=OP),functionsUID="fn")

    def bundle(self,text):
        if text is not None:
            fn = self.root/"orders"
            fn.mkdir(exist_ok=True)
            (fn/"index.ts").write_text(text)
        items = workloads.render("sbi-shop","shop","shop-api",self.root)["items"]
        cm = items[0]
        cm["metadata"].update(uid="source",creationTimestamp="2026-12-26T00:00:00Z")
        dep, = [i for i in items if i["kind"]=="Deployment" and i["metadata"]["name"]=="shop-functions"]
        dep["metadata"].update(uid="fn",resourceVersion="9",generation=2,
                               annotations={"supabase-manager.io/elastic-install":OP})
        dep["status"] = dict(readyReplicas=1,updatedReplicas=1,availableReplicas=1,replicas=1,observedGeneration=2)
        return cm,dep

    def test_base_dispatcher_without_user_functions(self):
        cm,dep = self.bundle(None)
        def call(verb,ref,*args,timeout):
            self.assertEqual(verb,"get")
            return host.encode(dep if ref=="deployment/shop-functions" else cm)
        self.assertEqual(view.inventory(call,self.target,True)[0],[])
        container = dep["spec"]["template"]["spec"]["containers"][0]
        for change in (dict(args=["start"]),dict(env=container["env"]+[dict(name="HA_VERIFY_JWT",value="false")])):
            with patch.dict(container,change),self.assertRaises(host.Stop):
                view.inventory(call,self.target,False)

    def test_bounded_read_and_conflicts(self):
        old,_ = self.bundle("never forward this previous source")
        cm,dep = self.bundle("private user function")
        anns = dep["metadata"]["annotations"]
        oldname,name = old["metadata"]["name"],cm["metadata"]["name"]
        history = dict(current=name,previous={"orders":oldname})
        anns["sbi.local/function-history"] = host.encode(history).decode()
        objects = {"deployment/shop-functions":dep,"configmap/"+name:cm,"configmap/"+oldname:old}
        def call(verb,ref,*args,timeout):
            self.assertEqual(verb,"get")
            return host.encode(objects[ref])
        self.assertEqual(view.inventory(call,self.target,False)[0],[{"name":"orders"}])
        rows,digest,pin = view.inventory(call,self.target,True)
        with patch.dict(old["metadata"],uid="recreated"):
            self.assertNotEqual(pin,view.inventory(call,self.target,True)[2])
        self.assertEqual(digest,project_worker.digest(cm["data"]))
        self.assertEqual(rows[0]["previous"]["sha256"],project_worker.digest(project_worker.sources(old)["orders"]))
        self.assertNotIn("private",str(rows))
        for obj,key,value in ((dep["metadata"],"uid","foreign"), (anns,"supabase-manager.io/elastic-install","x"),
                              (anns,"sbi.local/function-history",'{"current":"stale","previous":{}}'),
                              (dep["status"],"readyReplicas",0),(old,"immutable",False),
                              (cm["data"],"orders.index.ts","different"),
                              (cm["metadata"],"annotations",{"supabase-manager.io/elastic-install":"foreign"})):
            with patch.dict(obj,{key:value}),self.assertRaises((ValueError,host.Stop)):
                view.inventory(call,self.target,False)

    def test_project_scope_and_fixed_protocol(self):
        snap = dict(binding=BINDING,functions=[],revision=1)
        req = dict(BINDING,action="inventory")
        self.assertEqual(view.reply(snap,req),snap)
        for change in (dict(project="ha.k3s-"+"a"*32), dict(action="settings"), dict(change={}),dict(namespace="other")):
            with self.assertRaises(host.Stop):
                view.reply(snap,dict(req,**change))
        with self.assertRaises(host.Stop):
            view.grants("functionWrite")
        with patch.object(guard,"HERE",Path("/opt/kit/scripts/k3s")):
            files = guard.Files(OP)
            units = files.definitions(dict(gid=556))
            self.assertIn(b"SocketGroup=556",units[files.listener])
            self.assertIn(b"DynamicUser=yes",units[files.service])
            self.assertNotIn(b"CLUSTER_PROJECT_SOCKET_DIR",units[files.service])
            self.assertNotIn(b"testserver",units[files.service])
            self.assertNotEqual(files.socket,guard.Files("a"*32).socket)

    def test_realtime_timer_is_bound_and_separately_authorized(self):
        with patch.object(guard,"HERE",Path("/opt/kit/scripts/k3s")):
            files = guard.Files(OP)
            old = dict(gid=556,protocol=2)
            self.assertFalse(files.timers(old))
            self.assertEqual(len(files.definitions(old)),4)
            scope = dict(old,realtimeRecovery=1)
            units = files.definitions(scope)
            timer, = files.timers(scope)
            self.assertIn(b"OnUnitInactiveSec=60s",units[timer])
            service = units[files.recovery+".service"]
            self.assertIn(("worker_realtime.py "+OP+" "+host.digest(scope)).encode(),service)
            self.assertIn(("ReadWritePaths="+str(files.home)+"/changes").encode(),service)
            self.assertNotIn(b"StandardInput=socket",service)
        with self.assertRaises(host.Stop):
            view.grants("grant",["realtimeRecover"])
        permissions = view.grants("grant",["realtime.maxConcurrentUsers","realtimeRecover"])
        self.assertNotIn("serviceRollback",permissions)
        self.assertNotIn("realtimeRecover",view.grants("grant",["realtime.maxConcurrentUsers"]))

    def test_only_manager_is_switched_and_revalidated(self):
        manager = installer.MANAGER
        installed = dict(source={"files":"bound"},candidate=True,records={},
                         services={manager:"a"*32,"sbi-shop-servers.service":"b"*32,"sbi-shop-guard@.service":None})
        stopped = dict(installed["services"],**{manager:None})
        active = dict(installed,services=dict(stopped,**{manager:"c"*32}))
        state = Mock()
        state.journal = {"identity":"original","pin":"pin"}
        state.read.return_value = state.journal
        old,new = Mock(),Mock()
        for svc in (old,new):
            svc.host = state
            svc.services = {manager:Mock(path=self.root/"override.conf")}
            svc.names = list(stopped)
            svc.snapshot.return_value = stopped
            svc.local_records.return_value = {}
        old.describe.return_value = installed
        with patch.object(installer,"system") as system, patch.object(installer.units,"idle_guard"), \
             patch.object(installer.upgrade,"stopped",return_value=nullcontext()), \
             patch.object(installer.upgrade,"cold_copy",return_value=nullcontext(self.root/"db")), \
             patch.object(installer.upgrade,"observe",return_value=("wrong",{})) as observe, \
             patch.object(installer,"exchange") as exchange, patch.object(installer,"check_ready",return_value=(active,{})):
            with self.assertRaises(host.Stop):
                installer.switch(state,installed,old,new)
            exchange.assert_not_called()
            system.reset_mock()
            observe.return_value = ("original",{})
            self.assertEqual(installer.switch(state,installed,old,new)[0],active)
            self.assertEqual([c.args for c in system.call_args_list],[("stop",manager),("daemon-reload",),("start",manager)])
            exchange.assert_called_once()
            old.describe.return_value = active
            system.reset_mock()
            with self.assertRaises(host.Stop):
                installer.switch(state,installed,old,new)
            system.assert_not_called()

    def test_enroll_verify_and_restore_scoped_units(self):
        # Only systemd, live host evidence and the switch itself are simulated.
        # Exercise real plans, unit bytes, approval pins, receipts and retirement.
        f = guard.Files(OP)
        f.home,self.system = self.root/f.name,self.root/"units"
        self.system.mkdir()
        f.scope,f.current,f.socket = f.home/"scope.json",f.home/"current.json",self.root/"inventory.sock"
        h = Mock(state=self.root,target=self.target,binding="source")
        before = dict(services={installer.MANAGER:"a"*32,"server":"b"*32},records={})
        active = dict(before,services=dict(before["services"],**{installer.MANAGER:"c"*32}))
        h.journal = dict(phase="ready",active=before,identity="d"*64,pin="pin")
        runtime = dict(automatic=False,synchronous=1,configuration="read-only")
        h.read.return_value = h.journal
        receipt = self.root/"receipt.json"
        host.publish(receipt,host.encode(h.journal))
        path = self.root/"override.conf"
        previous,candidate = Mock(host=h,project=BINDING["project"]),Mock(host=h)
        for service,content,description in ((previous,b"old",before),(candidate,b"new",active)):
            unit = Mock(path=path)
            unit.content.return_value = content
            service.services = {installer.MANAGER:unit}
            service.describe.return_value = description
            service.local_records.return_value = {}
        def change(state,initial,source,target):
            self.assertEqual(path.read_bytes(),installer.override(source))
            path.write_bytes(installer.override(target))
            return target.describe(),runtime
        path.write_bytes(b"old")
        def make(*args):
            return dict(manifest="manifest",receipt=host.file_sha(receipt),source=h.binding,
                        original=host.sha(b"old"),inputs={str(path):host.sha(b"new")},target=self.target,
                        machine="machine",kit="/opt/kit",gid=321)
        with ExitStack() as stack:
            def replace(obj,attr,**kwargs):
                return stack.enter_context(patch.object(obj,attr,**kwargs))
            for mod in (installer,guard,installer.units):
                replace(mod,"trusted",side_effect=lambda p,**kw:Path(p))
            replace(installer,"SYSTEM",new=self.system)
            replace(guard,"HERE",new=Path("/opt/kit/scripts/k3s"))
            replace(guard,"file_sha",return_value="machine")
            replace(installer.standard,"Standard",side_effect=lambda h,**kw:candidate if kw else previous)
            replace(installer.units,"files",side_effect=lambda unit:[self.system/unit])
            replace(installer.units,"prop",side_effect=lambda unit,key:"active" if unit==installer.MANAGER else "inactive")
            replace(installer.units,"process")
            replace(installer.units,"proc_env",return_value={})
            replace(installer.upgrade,"check_exchange")
            replace(installer,"check_ready",side_effect=lambda h,s:(s.describe(),runtime))
            replace(installer,"projection",return_value=([],"proof"))
            replace(installer,"observe",return_value=[])
            replace(installer,"manager_peer",return_value=("3",331,"c"*32))
            replace(installer,"make_scope",side_effect=make)
            replace(installer,"check_paths")
            replace(installer,"verify_kit")
            replace(installer,"switch",side_effect=change)
            replace(f,"verify_files")
            system = replace(installer,"system")
            probe = replace(installer.http.client,"HTTPConnection").return_value.getresponse.return_value
            probe.status = 204
            probe.getheader.return_value = "1"
            proposed = installer.install(f,h,"manifest",None)
            system.assert_not_called()
            self.assertFalse(f.home.exists())
            self.assertEqual(installer.install(f,h,"manifest",proposed["approval"])["permissions"],[])
            self.assertEqual(path.read_bytes(),b"new")
            self.assertTrue(installer.verify(f,h,"manifest")["verified"])
            self.assertCountEqual([p.name for p in self.system.iterdir()],[f.service,f.listener])
            with self.assertRaises(host.Stop):
                installer.restore(f,h,"manifest",proposed["approval"])
            plan = installer.restore(f,h,"manifest",None)
            self.assertEqual(installer.restore(f,h,"manifest",plan["approval"])["state"],"restored")
            self.assertEqual(path.read_bytes(),b"old")
            self.assertEqual(list(self.system.iterdir()),[])
            self.assertFalse(f.home.exists())
            self.assertEqual((self.root/(f.name+"-"+plan["scope"])/"installer-original.json").read_bytes(),
                             receipt.read_bytes())
            h.save.assert_called_once()

    def test_review_grant_stale_and_independent_revoke(self):
        f = guard.Files(OP)
        f.home = self.root
        f.scope,f.current = self.root/"scope.json",self.root/"current.json"
        scope = dict(target=self.target,manifest="manifest",machine="machine",kit=str(guard.HERE.parents[1]))
        pin = host.digest(scope)
        host.publish(f.scope,host.encode(scope))
        host.publish(self.root/"ready",pin.encode())
        host.publish(self.root/"activation.json",host.encode(dict(scope=pin,identity="c"*64,
            active=dict(services={installer.MANAGER:"d"*32}))))
        with ExitStack() as stack:
            for mod in (installer,guard):
                stack.enter_context(patch.object(mod,"trusted",side_effect=lambda p,**kw:Path(p)))
            stack.enter_context(patch.object(guard,"file_sha",return_value="machine"))
            stack.enter_context(patch.object(f,"verify_files"))
            peer = stack.enter_context(patch.object(installer,"manager_peer",return_value=("5",33,"live")))
            observe = stack.enter_context(patch.object(installer,"observe",return_value=[]))
            first = installer.record(f,pin,None,installer.plan("install",OP,pin,{},None))
            self.assertEqual(first["permissions"],[])
            def run(action,approval=None):
                return installer.authorize(f,"manifest",action,approval)
            approved = run("names")["approval"]
            with self.assertRaises(host.Stop):
                run("versions",approved)
            observe.side_effect = ValueError("identity conflict")
            with self.assertRaises(ValueError):
                run("names",approved)
            self.assertEqual(f.access(pin),first)
            observe.side_effect = None
            self.assertEqual(run("names",approved)["permissions"],["functions.list"])
            stale = run("versions")["approval"]
            peer.return_value = ("6",33,"other")
            with self.assertRaises(host.Stop):
                run("versions",stale)
            self.assertEqual(run("versions",run("versions")["approval"])["revision"],3)
            observe.side_effect = peer.side_effect = AssertionError("revoke must not contact the cluster")
            revoked = run("revoke",run("revoke")["approval"])
            self.assertEqual((revoked["permissions"],revoked["revision"]),([],4))
            self.assertTrue((self.root/"1.json").exists())
            original = (self.root/"1.json").read_bytes()
            (self.root/"1.json").write_bytes(host.encode(dict(first,actor="unexpected")))
            with self.assertRaises(host.Stop):
                f.access(pin)
            (self.root/"1.json").write_bytes(original)
            host.publish(self.root/"5.json",b"{}")
            with self.assertRaises(host.Stop):
                f.access(pin)

    @unittest.skipUnless(sys.platform=="linux" and os.geteuid()==0,"isolated Linux process check")
    def test_linux_child_cannot_inherit_guard_credentials(self):
        import pwd
        f = Mock()
        f.lock.return_value = os.open(self.root,os.O_RDONLY)
        f.read_scope.return_value = dict(binding=BINDING)
        f.access.return_value = dict(action="names",revision=2,permissions=["functions.list"])
        account = pwd.getpwnam("nobody")
        with patch.object(guard,"manager_peer",return_value=("1",1,"current")), \
             patch.object(guard,"observe",return_value=[{"name":"orders"}]), \
             patch.object(guard.pwd,"getpwnam",return_value=account), \
             ExitStack() as stack:
            a,b = socket.socketpair()
            stack.enter_context(a)
            stack.enter_context(b)
            b.settimeout(3)
            b.sendall(host.encode(dict(BINDING,action="inventory"))+b"\n")
            guard.handle(f,"pin",a)
            self.assertEqual(host.decode(b.recv(2048))["functions"],[{"name":"orders"}])

    @unittest.skipUnless(sys.platform=="linux" and os.geteuid()==0,"isolated Linux process check")
    def test_linux_manager_definition_exchange(self):
        path = self.root/"manager.conf"
        host.publish(path,b"original",0o644)
        with patch.object(installer,"trusted",side_effect=lambda p,**kw:Path(p)), \
             patch.object(installer.units,"trusted",side_effect=lambda p,**kw:Path(p)):
            with self.assertRaises(host.Stop):
                installer.exchange(path,b"foreign",b"new")
            installer.exchange(path,b"original",b"new")
            installer.exchange(path,b"new",b"original")
            self.assertEqual(path.read_bytes(),b"original")


if __name__=="__main__":
    unittest.main()

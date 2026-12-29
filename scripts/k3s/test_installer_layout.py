"""Two project controls on one host. No SQL, deployment, or systemd writes."""
from pathlib import Path
from contextlib import nullcontext
import os
import socket
import sys
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, call, patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_host as host
import installer_layout as layouts
import installer_standard as standard
import installer_units as units
import installer_upgrade as upgrade
import installer_recovery as recovery
import installer_worker
import project_control


class Dedicated(unittest.TestCase):
    def setUp(self):
        self.identity=dict(name="shop",namespace="sbi-shop",operation="a"*32,cluster="cluster",
                           namespaceUID="ns",keysUID="keys")
        self.binding=dict(self.identity,api="https://api.example.test",tokenFile=str(units.CREDENTIALS/"token"))
        self.layout=self.resolve("/run/sbi-shop-join/control.sock")
        self.env=dict(SBI_JOIN_PROJECT="shop",SBI_JOIN_NAMESPACE="sbi-shop",SBI_JOIN_NAMESPACE_UID="ns",
                      SBI_JOIN_CLUSTER="cluster",SBI_JOIN_OPERATION="a"*32,SBI_JOIN_SERVER="10.0.0.1",
                      SBI_MANAGER_GID="321",SBI_OFFLINE_DIR="/srv/bundle",SBI_BUNDLE_DIGEST="b"*64)

    def resolve(self,control):
        return layouts.resolve(control,self.binding,self.identity,self.binding["api"])

    def test_all_or_nothing_selection(self):
        x=self.layout
        self.assertEqual((x.servers,x.guard,x.socket),("sbi-shop-servers.service","sbi-shop-guard@.service","sbi-shop-guard.socket"))
        self.assertEqual(x.local,Path("/var/lib/sbi-shop-join"))
        self.assertEqual(x.join,Path("/opt/sbi-shop-control/join.env"))
        self.assertEqual(x.starter,Path("/var/lib/sbi-shop-starter"))
        self.assertIs(self.resolve(str(layouts.DEFAULT.control)),layouts.DEFAULT)
        for path in ("/run/sbi-old-join/control.sock","/run/sbi-shop-join/../sbi-project-join/control.sock",
                     "/run/sbi-shop-join/admin.sock","/run/sbi-shop-join//control.sock"):
            with self.assertRaises(host.Stop):
                self.resolve(path)
        self.binding["operation"]="e"*32
        with self.assertRaises(host.Stop):
            self.resolve(str(x.control))

    def test_registration_and_guard_trust_are_independent(self):
        x=self.layout
        trust=dict(cluster="cluster",operation="a"*32,bundle="/srv/bundle",digest="b"*64,hosts=[])
        with patch.object(layouts.grp,"getgrnam",return_value=SimpleNamespace(gr_gid=321)), \
             patch.object(layouts,"trusted") as trusted:
            trusted.return_value.read_bytes.return_value=host.encode(trust)
            x.verify_join(self.env,self.identity)
            for key in ("SBI_JOIN_PROJECT","SBI_JOIN_NAMESPACE","SBI_JOIN_NAMESPACE_UID","SBI_JOIN_OPERATION",
                        "SBI_JOIN_CLUSTER","SBI_BUNDLE_DIGEST","SBI_MANAGER_GID"):
                with self.assertRaises(host.Stop):
                    x.verify_join(dict(self.env,**{key:"other"}),self.identity)
            with self.assertRaises(host.Stop):
                layouts.DEFAULT.verify_join(dict(self.env,SBI_JOIN_PROJECT="old"),self.identity)
            trusted.return_value.read_bytes.return_value=host.encode(dict(trust,operation="f"*32))
            with self.assertRaises(host.Stop):
                x.verify_join(self.env,self.identity)

    def fragments(self,unit):
        folder=Path("/etc/systemd/system")
        names=[folder/unit]
        path=Path(__file__).resolve().parents[2]/"deploy"/unit.replace("sbi-shop-","sbi-project-")
        text=path.read_text().replace("sbi-project-servers","sbi-shop-servers").replace(
            "sbi-project-guard","sbi-shop-guard").replace("/opt/sbi/scripts/k3s",str(self.layout.root)).replace(
            "/etc/sbi/manager/join.env",str(self.layout.join))
        if unit==units.MANAGER:
            names.append(folder/(unit+".d")/"shop.conf")
            return names,[text,"[Service]\nSupplementaryGroups=\nSupplementaryGroups=sbi-shop-control\n"
                               "ExecStart=\nExecStart=/opt/sbi-shop-control/manager\n"]
        if unit==self.layout.servers:
            text=text.replace("Directory=sbi-project-join","Directory=sbi-shop-join").replace(
                "/sbi-project-join","/sbi-shop-join").replace("Group=sbi-manager","Group=sbi-shop-control")
            text="\n".join(line for line in text.splitlines() if not line.startswith("EnvironmentFile=/etc/sbi/"))
        if unit==self.layout.guard:
            text+="\nBindReadOnlyPaths=/opt/sbi-shop-control/binding.json:/run/sbi-starter-trust.json\n" \
                  "Environment=SBI_STARTER_TRUST=/run/sbi-starter-trust.json\n" \
                  "BindPaths=/var/lib/sbi-shop-starter:/var/lib/sbi-starter-join\n" \
                  "ReadWritePaths=/var/lib/sbi/v3/shop /var/lib/sbi-starter-join\n"
        return names,[text]

    def test_unified_release_replaces_both_commands_and_keeps_the_guard_view(self):
        x = self.layout
        service = standard.Standard.__new__(standard.Standard)
        service.layout,service.view,service.worker,service.control = x,"policy",None,None
        service.inventory_kit = Path("/opt/current")
        service.host = SimpleNamespace(kit=Path("/opt/legacy"),journal=dict(pin="gate"))
        service.args = SimpleNamespace(operation=self.identity["operation"])
        service.services = {}
        service.variables = {x.servers:{},x.guard:{"SBI_STANDARD_VIEW":"policy"}}
        for name,kind in ((units.MANAGER,"manager"),(x.servers,"project_servers"),(x.guard,"project_node_guard")):
            paths,parts = self.fragments(name)
            with patch.object(units,"files",return_value=paths), \
                 patch.object(units,"trusted",side_effect=lambda p:SimpleNamespace(read_text=lambda:parts[paths.index(p)])), \
                 patch.object(units.Unit,"original",return_value="pinned"):
                service.services[name] = units.Unit(service.host,name,kind,x)
        previous = installer_worker.overrides(service)
        descriptor = project_control.local()
        with patch.object(standard,"trusted",side_effect=lambda p:p), \
             patch.object(Path,"stat",return_value=SimpleNamespace(st_mode=0o755)), \
             patch.object(project_control,"descriptor",return_value=descriptor):
            service.bind_control()
        active = installer_worker.overrides(service)
        self.assertEqual(active.keys(),previous.keys())
        for name in (x.servers,x.guard):
            path = service.services[name].path
            self.assertEqual(active[path],previous[path].replace(b"/opt/legacy/",b"/opt/current/").replace(
                b"\nEnvironment=SBI_STANDARD_VIEW=policy",b"").rstrip()+b"\nEnvironment=SBI_PROJECT_CONTROL="+
                descriptor["release"].encode()+b"\n"+(b"Environment=SBI_STANDARD_VIEW=policy\n" if name==x.guard else b""))
        self.assertIn(b"SBI_PROJECT_CONTROL=",active[service.services[units.MANAGER].path])

    def test_scoped_overrides_and_mixed_service_rejection(self):
        x=self.layout
        kit=SimpleNamespace(kit=Path("/opt/release"))
        for unit,kind in [(units.MANAGER,"manager"),(x.servers,"project_servers"),(x.guard,"project_node_guard")]:
            paths,parts=self.fragments(unit)
            def load(p):
                return SimpleNamespace(read_text=lambda:parts[paths.index(p)])
            with patch.object(units,"files",return_value=paths),patch.object(units,"trusted",side_effect=load), \
                 patch.object(units.Unit,"original",return_value="pinned"):
                entry=units.Unit(kit,unit,kind,x)
                self.assertTrue(entry.executable.is_relative_to(x.root))
                self.assertEqual(entry.new,entry.old.replace(str(entry.executable),str(entry.target)))
                if unit==x.servers:
                    self.assertIn("--socket "+str(x.control),entry.new)
                    for change in (str(x.control),str(x.local),str(x.guard_path),str(x.join),x.socket):
                        with self.assertRaises(host.Stop):
                            parts[0]=self.fragments(unit)[1][0].replace(change,change.replace("shop","project"))
                            units.Unit(kit,unit,kind,x)
                if unit==units.MANAGER:
                    for change in ("ExecStart=/opt/foreign/manager","ExecStartPre=/bin/true","Wants=sbi-project-servers.service"):
                        parts[-1]=self.fragments(unit)[1][-1]+change+"\n"
                        with self.assertRaises(host.Stop):
                            units.Unit(kit,unit,kind,x)
                if unit==x.guard:
                    parts[0]=parts[0].replace("/var/lib/sbi-shop-starter","/var/lib/sbi-old-starter")
                    with self.assertRaises(host.Stop):
                        units.Unit(kit,unit,kind,x)
        paths,parts=self.fragments(x.socket)
        x.check_unit(x.socket,paths,parts)
        with self.assertRaises(host.Stop):
            x.check_unit(x.socket,paths,[parts[0].replace("sbi-shop-guard","sbi-project-guard")])

    def test_switch_and_rollback_use_only_bound_server_and_guard(self):
        x=self.layout
        s=standard.Standard.__new__(standard.Standard)
        s.layout=x
        s.names=[units.MANAGER,x.servers,x.guard]
        s.worker=None
        s.host=Mock()
        s.status,s.snapshot=Mock(),Mock()
        s.describe=Mock(return_value={"active":"original"})
        s.host.journal={"review":{"servicesSHA256":host.digest(s.describe())}}
        with patch.object(units,"stage"),patch.object(units,"prop",return_value="active") as prop, \
             patch.object(units,"system",return_value="") as guard,patch.object(standard,"system") as system, \
             patch.object(Path,"is_socket",autospec=True,side_effect=lambda p:p==x.control), \
             patch.object(standard,"wait_for",side_effect=lambda fn,msg:self.assertTrue(fn())):
            for reverse in (False,True):
                s.stop(reverse)
                s.stage(Path("/candidate"),Path("/original") if reverse else None)
                s.frozen(reverse)
                s.start(not reverse)
            self.assertEqual(system.call_args_list,[call("stop",units.MANAGER),call("stop",x.servers),
                call("start",x.servers),call("start",units.MANAGER)]*2)
            self.assertEqual(prop.call_args_list,[call(x.socket,"ActiveState")]*6)
            self.assertEqual([c.args[-1] for c in guard.call_args_list],["sbi-shop-guard@*.service"]*6)
            guard.return_value="sbi-shop-guard@busy.service"
            system.reset_mock()
            with self.assertRaises(host.Stop):
                s.stop(False)
            system.assert_not_called()
            guard.return_value=""
            s.describe.return_value={"active":"restarted"}
            with self.assertRaises(host.Stop):
                s.stop(False)
            system.assert_not_called()

    def test_only_final_status_child_can_finish_before_strict_idle(self):
        x=self.layout
        peer=Path("/proc/42")
        origin=("socket",1,2,"server","42",123)
        row="sbi-shop-guard@12-42-123.service loaded active running"
        with patch.object(units,"guard_state") as state,patch.object(units,"guard_units") as listing, \
             patch.object(units,"prop",return_value="active"),patch.object(units.time,"sleep") as sleep:
            state.side_effect=[(origin,10,0),(origin,13,1),(origin,13,0),(origin,13,0)]
            listing.side_effect=["",row,"",""]
            before=units.before_inspection(x,peer)
            units.finish_inspection(x,peer,before,3)
            sleep.assert_called_once()
            for change in (row.replace("42","43"),row.replace("123","321"),row.replace("12-","11-"),
                           row.replace("active","failed"),row+"\n"+row):
                state.side_effect=[(origin,13,1)]
                listing.side_effect=[change]
                with self.assertRaises(host.Stop):
                    units.finish_inspection(x,peer,before,3)
            for changed in ((origin,14,0),(origin,12,0),(("other",*origin[1:]),13,0),(origin,13,2)):
                state.side_effect=[changed]
                with self.assertRaises(host.Stop):
                    units.finish_inspection(x,peer,before,3)
            state.side_effect=[(origin,13,1)]
            listing.side_effect=[row]
            with patch.object(units.time,"monotonic",side_effect=[0,3]),self.assertRaises(host.Stop):
                units.finish_inspection(x,peer,before,3)

    def test_unstopped_attempt_requires_same_process_profile_recovery_and_authenticated_receipt(self):
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(host,"trusted",side_effect=lambda p,**kw:Path(p)), \
             patch.object(upgrade,"trusted",side_effect=lambda p,**kw:Path(p)), \
             patch.object(host,"verify_kit",return_value={"commit":"a"*40}), \
             patch.object(host,"secret",side_effect=lambda p:p.encode()), \
             patch.object(host,"file_sha",return_value="test-machine"), \
             patch.object(units,"STAGE",Path(tmp)/"stage"):
            root=Path(tmp)
            config=dict(standard={"tenant":"shop"},state=str(root/"first"),masterFile="master",
                        recoveryKeyFile="key",recovery={"bundle":"same-point"})
            profile=root/"first.json"
            profile.write_bytes(host.encode(config))
            prior=host.Host(root/"old","c"*64,profile)
            service=Mock(layout=self.layout,db=root/"manager.db")
            service.names=[units.MANAGER,self.layout.servers,self.layout.guard]
            desc=dict(source=dict(files="original"),candidate=False,records={},services={
                units.MANAGER:"a"*32,self.layout.servers:"b"*32,self.layout.guard:None})
            service.original.return_value=desc["source"]
            service.describe.return_value=desc
            prior.capacity=Mock()
            prior.check_recovery=Mock(return_value="seal")
            with patch.object(upgrade,"observe",return_value=("identity",{"revision":1})):
                review=upgrade.plan(prior,service,False)
            pin=host.digest([prior.binding,review["approval"]])
            prior.save("stopping",pin=pin,original=desc["source"],identity="identity",review=review,recoveryDigest="seal")
            receipt=prior.state/"receipt.json"
            previous=dict(kit=str(prior.kit),manifest=prior.manifest,profile=str(profile),
                          receiptSHA256=upgrade.file_sha(receipt))
            cfg=root/"next.json"
            cfg.write_bytes(host.encode(dict(config,state=str(root/"next"),previousAttempt=previous)))
            new=host.Host(root/"new","d"*64,cfg)
            def check(d=desc,identity="identity",runtime=None,recovery="seal"):
                return upgrade.check_previous(new,service,d,identity,runtime or {"revision":1},recovery)
            self.assertEqual(check(),previous["receiptSHA256"])
            for change in (dict(identity="other"),dict(runtime={"revision":2}),dict(recovery="other"),
                           dict(d=dict(desc,services={**desc["services"],units.MANAGER:"c"*32}))):
                with self.assertRaises(host.Stop):
                    check(**change)
            for path in (prior.state/"receipt.next",upgrade.gate(service,pin,"waiting"),
                         upgrade.gate(service,pin,"release"),upgrade.stage_path(service,pin,False).parent):
                path.touch()
                with self.assertRaises(host.Stop):
                    check()
                path.unlink()
            new.cfg["standard"]["tenant"]="other"
            with self.assertRaises(host.Stop):
                check()
            new.cfg["standard"]["tenant"]="shop"
            prior.save("stopped")
            new.cfg["previousAttempt"]["receiptSHA256"]=upgrade.file_sha(receipt)
            with self.assertRaises(host.Stop):
                check()
            row=host.decode(receipt.read_bytes())
            row["record"]["phase"]="stopping"
            receipt.write_bytes(host.encode(row))
            new.cfg["previousAttempt"]["receiptSHA256"]=upgrade.file_sha(receipt)
            with self.assertRaises(host.Stop):
                check()

    def test_service_audit_cannot_authorize_or_substitute_for_a_recovery_point(self):
        s=standard.Standard.__new__(standard.Standard)
        s.names=[units.MANAGER,self.layout.servers,self.layout.guard]
        s.layout=self.layout
        s.db,s.env,s.args="/catalog",{},SimpleNamespace(project="shop")
        s.host=SimpleNamespace(journal={},cfg={"recovery":{}},kind="standard",target={},inspect=Mock())
        s.check,s.describe=Mock(),Mock(return_value={"source":"one"})
        s.topology=Mock(return_value=nullcontext((None,None,None,dict(quorum="ready",sync=1,voters=2))))
        result=s.audit()
        self.assertEqual(result["control"],str(self.layout.control))
        self.assertFalse(result["automatic"])
        self.assertNotIn("approval",result)
        self.assertFalse(any(result[k] for k in ("authorized","databaseVerified","recoveryVerified")))
        with self.assertRaises(host.Stop):
            recovery.check(s.host,1800000000,True)
        s.describe.side_effect=[{"source":"one"},{"source":"other"}]
        with self.assertRaises(host.Stop):
            s.audit()

    @unittest.skipUnless(sys.platform=="linux","SO_PEERCRED")
    def test_peer_pid_is_checked_before_any_request(self):
        with tempfile.TemporaryDirectory() as folder,socket.socket(socket.AF_UNIX) as listener:
            path=Path(folder)/"control.sock"
            listener.bind(str(path))
            path.chmod(0o660)
            listener.listen()
            listener.settimeout(3)
            peer=Path("/proc")/str(os.getpid())
            with self.assertRaises(host.Stop):
                standard.rpc(path,dict(action="status"),peer=Path("/proc")/str(os.getppid()))
            with listener.accept()[0] as rejected:
                self.assertEqual(rejected.recv(64),b"")
            seen=[]
            def serve():
                with listener.accept()[0] as conn:
                    seen.append(conn.recv(128))
                    conn.sendall(b'{"ok":true}\n')
            thread=threading.Thread(target=serve)
            thread.start()
            self.assertEqual(standard.rpc(path,dict(action="status"),peer=peer),dict(ok=True))
            thread.join(3)
            self.assertEqual(seen,[b'{"action":"status"}\n'])

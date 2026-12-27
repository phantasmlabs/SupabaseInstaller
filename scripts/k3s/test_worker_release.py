"""Exercise an in-place protocol-2 upgrade without a production cluster."""
from contextlib import ExitStack, nullcontext
from pathlib import Path
from types import SimpleNamespace
import os
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_host as ih
import worker_release as release
from worker_release import guard, ledger, units, upgrade, worker


class Release(unittest.TestCase):
    def test_old_or_mismatched_drill_is_not_a_new_baseline(self):
        active = dict(assets="a"*64,functions="f"*64)
        evidence = {}
        report = dict(docker=dict(evidence=evidence))
        with patch.object(release.recovery,"receipt",return_value=report), \
             patch.object(release.recovery,"joint",return_value="seal") as joint:
            for value in (None,"b"*64,"a"*64):
                if value:
                    evidence["assetsSHA256"] = value
                if value==active["assets"]:
                    self.assertEqual(release.check_point(dict(system="1"),{},active,fresh=True),"seal")
                else:
                    with self.assertRaises(ih.Stop):
                        release.check_point(dict(system="1"),{},active,fresh=True)
                self.assertEqual(joint.call_args.args[-2:],(True,dict(system="1",functionsSHA256="f"*64)))

    def test_preserve_history_and_revoke_after_exchange(self):
        # Use real grants, change MACs, scope and unit bytes. Substitute the
        # host trust boundary, live probes, Linux service manager and renameat2.
        with ExitStack() as stack:
            root = Path(stack.enter_context(tempfile.TemporaryDirectory())).resolve()
            def replace(module,name,**kw):
                return stack.enter_context(patch.object(module,name,**kw))
            for module in (release,ledger,guard,units,worker):
                replace(module,"trusted",side_effect=lambda p,**kw:Path(p))
            replace(guard,"file_sha",return_value="machine")
            replace(worker,"SYSTEM",new=root)
            op = "b"*32
            old,new = [guard.Files(op,kit=Path("/opt")/name) for name in ("old","new")]
            for f in (old,new):
                f.home,f.scope,f.current = root,root/"scope.json",root/"current.json"
                replace(f,"verify_files",side_effect=lambda scope: [
                    self.assertEqual((root/n).read_bytes(),data)
                    for n,data in (new if scope["kit"]==str(new.kit) else old).definitions(scope).items()])
            ledger.initialize(old)
            h = Mock(binding="host",target=dict(identity=dict(operation=op)),kit=Path("/opt/base"),manifest="original")
            h.mac.side_effect = lambda record:ledger.signature(b"key",b"host",record)
            base = dict(revision=1,assets="before",functionsSHA256="before",synchronous=1,automatic=False)
            runtime = dict(base,revision=2,assets="after",functionsSHA256="after")
            report = dict(schema=68,binding="shop")
            h.inspect.return_value = report
            h.journal = dict(identity=ih.digest([upgrade.equivalent(report),base]),pin="gate")
            h.read.return_value = h.journal
            ih.publish(root/"installer-original.json",b"receipt")
            def make(f,h,original,service,runtime,manifest):
                return dict(protocol=2,realtimeRecovery=1,kit=str(f.kit),manifest=manifest,source=h.binding,
                            gid=301,target=h.target,machine="machine",baseRuntime=base,receipt=ih.sha(b"receipt"),
                            revision=1,assets="before",functions="before")
            scope = dict(make(old,h,None,None,base,"old"),projection="initial")
            pin = ih.digest(scope)
            before = dict(services={units.MANAGER:"a"*32,"server":"d"*32},records={})
            after = dict(before,services=dict(before["services"],**{units.MANAGER:"c"*32}))
            ih.publish(old.scope,ih.encode(scope))
            ih.publish(root/"activation.json",ih.encode(dict(active=before,scope=pin,identity=h.journal["identity"])))
            ih.publish(root/"ready",pin.encode())
            ev = None
            for action,allow in (("install",None),("versions",None),("grant",["deploy"])):
                ev = worker.record(old,pin,ev,worker.plan(action,op,pin,{},None,allow))
            log = ledger.Ledger(old,scope)
            item = dict(metadata=dict(uid="uid"))
            log.begin(dict(kind="enableDispatcher",head=pin,source="config",references={"original":"pin"}),"ok")
            log.prepare(item)
            log.finish(dict(revision=2,assets="after",functions="after",projection="confirmed"),
                       dict(configUID="uid",source=ih.digest(item)))
            previous = ledger.Ledger(old,scope)
            preserved = [old.current,root/"issuer",*root.glob("[0-9].json"),*(root/"changes").iterdir()]
            checks = {p:ih.file_sha(p) for p in preserved}
            path = root/"override.conf"
            source,target = Mock(),Mock()
            for service,active,content in ((source,before,b"old"),(target,after,b"new")):
                service.host = h
                service.names = [units.MANAGER,"server"]
                service.services = {units.MANAGER:Mock(path=path)}
                service.services[units.MANAGER].content.return_value = content
                service.describe.return_value = active
                service.snapshot.return_value = dict(before["services"],**{units.MANAGER:None})
                service.local_records.return_value = {}
                service.runtime.return_value = runtime
            for p,raw in release.definitions(old,scope,source).items():
                ih.publish(p,raw)
            replace(release.standard,"Standard",side_effect=lambda h,inventory_kit=None:
                    target if inventory_kit==new.kit else source)
            replace(worker,"make_scope",side_effect=make)
            replace(worker,"check_ready",side_effect=lambda h,s,current:(s.describe(),runtime))
            replace(guard,"manager_peer",side_effect=lambda s:("1",202,
                    (after if s["kit"]==str(new.kit) else before)["services"][units.MANAGER]))
            replace(guard,"check_inputs")
            replace(guard,"observe")
            writer = replace(release.worker_executor,"check_grant",return_value="evidence")
            replace(release,"check_point",return_value="proof")
            replace(release,"verify_kit")
            replace(units,"prop",side_effect=lambda _,key:"0" if key=="NConnections" else "inactive")
            replace(units,"idle_guard")
            system = replace(units,"system")
            replace(upgrade,"stopped",side_effect=lambda _:nullcontext())
            replace(upgrade,"cold_copy",side_effect=lambda _:nullcontext(root/"cold"))
            def swap(a,b):
                os.rename(a,root/"tmp")
                os.rename(b,a)
                os.rename(root/"tmp",b)
            if sys.platform!="linux":
                replace(upgrade,"atomic_swap",side_effect=swap)
            cfg = root/"recovery.json"
            ih.publish(cfg,b"{}")
            args = SimpleNamespace(current_manifest="old",manifest="new",current_scope=pin,approve=None,
                                   recovery_profile=cfg,recovery_sha256=ih.file_sha(cfg))
            plan = release.handoff(h,old,new,args)
            args.approve = plan["approval"]
            writer.return_value = "drift"
            with self.assertRaisesRegex(ih.Stop,"expired plan"):
                release.handoff(h,old,new,args)
            system.assert_not_called()
            writer.return_value = "evidence"
            result = release.handoff(h,old,new,args)
            self.assertEqual([c.args for c in system.call_args_list],
                             [("stop",units.MANAGER),("daemon-reload",),("start",units.MANAGER)])
            self.assertEqual(result["configurationRevision"],2)
            self.assertFalse(result["newRecoveryRequired"])
            for p,d in checks.items():
                self.assertEqual(ih.file_sha(p),d)
            successor = new.read_scope(result["scope"])
            self.assertEqual(new.access(result["scope"]),ev)
            log = ledger.Ledger(new,successor)
            self.assertEqual(log.current,previous.current)
            self.assertEqual(log.sources,previous.sources)
            with self.assertRaises(ih.Stop):
                log.begin(dict(head=previous.head),"stale")
            with self.assertRaises(ih.Stop):
                ledger.Ledger(new,dict(successor,handoffs=[dict(successor["handoffs"][0],head="bad")]))
            withdrawn = worker.record(new,log.pin,ev,worker.plan("revoke",op,log.pin,{},None))
            self.assertEqual(withdrawn["permissions"],[])
            self.assertEqual(new.access(log.pin),withdrawn)
            receipt = root/("release-"+log.pin)/"handoff.json"
            doc = ih.decode(receipt.read_bytes())
            doc["record"]["previous"]["manifest"] = "unknown"
            receipt.write_bytes(ih.encode(doc))
            with self.assertRaises(ih.Stop):
                release.verify_handoff(h,new,successor)

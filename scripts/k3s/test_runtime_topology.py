import copy
import json
import os
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch,Mock

import checkpoint
import elastic_pg
import project_services
import runtime_topology as runtime
import runtime_baseline
import v3
import v3_reads


def moved():
    a,b,c=[dict(name=v,uid=v,ip="10.0.0."+str(i+1)) for i,v in enumerate("abc")]
    name="shop-pg-b"
    refs=["shop-pg-c","shop-pg-g1-c"]
    path=str(elastic_pg.ROOT/"o"/name)
    s=dict(primary=name,uid="winner",winner=name,generation=1,receiverNames=refs,nextReceivers=refs,
           anchor=b,leader=b,followers=[c,a],remaining=[c,a],serviceUID="svc",selector={"sbi-writer":name},
           path=path,newPath=path,phase="watch",armed=dict(system="42",timeline=2,container="old",floor="0/A",
           uids=dict(zip(refs,("peer","retired"))),started=dict.fromkeys(refs,"start")))
    return dict(identity=dict(db=a,replicas=[b,c],cluster="k",namespaceUID="ns"),name="shop",namespace="demo",
                cluster="k",operation="o",keysUID="secret",installed=True,
                database=dict(node=a,uid="secret",failover=s,replication=dict(uid="stream",synchronous=True,
                    identity=dict(cores=[b,c],deployment="origin",service="svc",system="42"))))


def target(call,r,ref):
    if ref.startswith("secret/"):
        return dict(metadata=dict(uid="stream"),immutable=True)
    s=r["database"]["failover"]
    name=ref.split("/")[1]
    node=s["followers"][s["receiverNames"].index(name)]
    return dict(metadata=dict(uid=s["armed"]["uids"][name]),spec=dict(
        selector=dict(matchLabels={"sbi-writer":name,"sbi-standby":name}),template=dict(spec=dict(
        nodeName=node["name"],volumes=[dict(hostPath=dict(path=str(elastic_pg.ROOT/"o"/name)))]))))


class RuntimeTests(unittest.TestCase):
    def test_controller_cache_is_isolated_and_legacy_cache_is_never_consumed(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/"project"
            record=moved()
            with checkpoint.locked(path) as j:
                j.write(record)
            with patch.dict(os.environ,HOME=str(path)):
                with v3.controller_home(path):
                    home=Path(os.environ["HOME"])
                    self.assertNotEqual(path,home)
                    self.assertEqual(home.stat().st_mode & 0o777,0o700)
                self.assertFalse(home.exists())
                self.assertEqual(os.environ["HOME"],str(path))
            with checkpoint.controller(path) as ctrl:
                cache=path/".kube"
                discovery=cache/"cache/discovery/127.0.0.1_6443/apps/v1"
                discovery.mkdir(parents=True)
                http=cache/"cache/http"
                temporary=http/".diskv-temp"
                temporary.mkdir(parents=True)
                for d in (cache,*[p for p in cache.rglob("*") if p.is_dir()]):
                    d.chmod(0o700)
                for entry in (discovery/"serverresources.json",http/("a"*64)):
                    entry.write_bytes(b"opaque")
                    entry.chmod(0o660)
                with checkpoint.runtime_transaction(path) as j:
                    j.acquire()
                    self.assertEqual(j.controller_pin(),ctrl.epoch.decode())
                    self.assertEqual(j.read(),record)
                self.assertEqual(entry.read_bytes(),b"opaque")
                def refuses():
                    with self.assertRaises(ValueError),checkpoint.runtime_transaction(path) as j:
                        j.acquire()
                for item in (cache/"config",http/"unknown",temporary/"pending",discovery/"extra.json",path/"other"):
                    item.write_bytes(b"foreign")
                    item.chmod(0o600)
                    refuses()
                    item.unlink()
                link=cache/"linked"
                link.symlink_to(http)
                refuses()
                link.unlink()
                os.link(entry,path.parent/"alias")
                refuses()
                (path.parent/"alias").unlink()
                entry.chmod(0o666)
                refuses()

    def test_controller_authorizes_native_and_completed_single_evolution_only(self):
        live=moved()
        runtime.controller_source(live,"k")
        root=copy.deepcopy(live)
        del root["cluster"],root["identity"]["replicas"]
        root["identity"]["single"]=True
        root["evolution"]=dict(phase="complete",ha=live)
        runtime.controller_source(root,"k")
        for row,changes in (
                (root,dict(cluster="other",keysUID="other",operation="other",runtimeMaintenance=True)),
                (root["identity"],dict(cluster="other",namespaceUID="other",db={},single=False)),
                (root["evolution"],dict(phase="backup")),
                (live,dict(cluster="other",namespace="other",installed=False)),
                (live["identity"],dict(cluster="other",namespaceUID="other",replicas=[]))):
            for key,value in changes.items():
                with self.subTest(key=key),patch.dict(row,{key:value}),self.assertRaises(ValueError):
                    runtime.controller_source(root,"k")
        del live["cluster"]
        for record in (live,root):
            with self.assertRaises(ValueError):
                runtime.controller_source(record,"k")

    def test_controller_exclusion_epoch_and_read_only_preview(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/"project"
            with checkpoint.locked(path) as j:
                j.write({"operation":"op"})
            with checkpoint.controller(path) as watch:
                with self.assertRaises(checkpoint.RuntimeBusy), checkpoint.controller(path):
                    self.fail()
                with checkpoint.controller_tick(watch),checkpoint.runtime_preview(path) as preview:
                    epoch=preview.controller_pin()
                    self.assertEqual(epoch,watch.epoch.decode())
                    with self.assertRaises(ValueError):
                        preview.write({"operation":"op"})
                    with self.assertRaises(checkpoint.RuntimeBusy),checkpoint.locked(path,reader_journal=True):
                        self.fail()
                with self.assertRaises(checkpoint.RuntimeBusy),checkpoint.locked(path,reader_journal=True):
                    self.fail()
                with checkpoint.locked(path,runtime=True,reader_journal=True) as release:
                    self.assertEqual(epoch,release.controller_pin())
                    with self.assertRaises(checkpoint.RuntimeBusy),checkpoint.runtime_reader(path):
                        self.fail()
                    with self.assertRaises(checkpoint.RuntimeBusy),checkpoint.controller_tick(watch):
                        self.fail()
                    release.write(dict(operation="op",runtimeMaintenance=dict(nonce="x")))
                with self.assertRaisesRegex(ValueError,"reconciliation"),checkpoint.controller_tick(watch):
                    self.fail()
            with checkpoint.locked(path,reader_journal=True) as j:
                self.assertIsNone(j.controller_pin())

    def test_departed_controller_cannot_be_replaced_during_apply(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/"project"
            w=checkpoint.controller(path)
            w.__enter__()
            with checkpoint.locked(path,runtime=True,reader_journal=True) as j:
                self.assertTrue(j.controller_pin())
                w.__exit__(None,None,None)
                with self.assertRaisesRegex(ValueError,"stopped"):
                    j.controller_pin()
                with self.assertRaises(checkpoint.RuntimeBusy),checkpoint.controller(path):
                    self.fail()

    def test_post_promotion_targets_and_changed_bindings(self):
        r=moved()
        with patch.object(runtime.v3_evolve,"_get",side_effect=target):
            result=runtime.targets(None,r,"origin")
            self.assertEqual([v["metadata"]["uid"] for v in result.values()],["peer","retired"])
            for key,bad in [("primary","shop-pg"),("anchor",r["identity"]["db"]),("path","/tmp"),
                            ("selector",{"sbi-v3-database":"o"}),("failures",1),("suspected",True),
                            ("receiverNames",["shop-pg-c"]),("phase","returning"),("armed",None)]:
                with self.subTest(key=key), self.assertRaises(ValueError):
                    changed=copy.deepcopy(r)
                    changed["database"]["failover"][key]=bad
                    runtime.targets(None,changed,"origin")
            with self.assertRaises(ValueError):
                runtime.targets(None,r,"foreign")

    def test_sample_only_allows_expected_restarts_and_advancing_wal(self):
        r=moved()
        old=r["database"]["failover"]["armed"]
        sample=copy.deepcopy(old)
        sample["started"]["shop-pg-c"]="new"
        sample["floor"]="0/B"
        def controller(call,record,sink,transport):
            def observe():
                record["database"]["failover"]["armed"]=sample
                sink.write(record)
            return SimpleNamespace(guard=Mock(),observe=observe,offline=False)
        with patch.object(runtime.core_failover,"Controller",controller):
            with self.assertRaisesRegex(ValueError,"outside"):
                runtime.observe(None,r)
            self.assertEqual(runtime.observe(None,r,restarted={"shop-pg-c"}),sample)
            for k,bad in (("timeline",3),("system","13"),("uids",{}),("floor","0/9"),("container",None)):
                with patch.dict(sample,{k:bad}), self.assertRaises(ValueError):
                    runtime.observe(None,r,restarted={"shop-pg-c"})
        self.assertEqual(old["floor"],"0/A")

    def test_legacy_inventory_never_adopts_live_uids_without_expected_receipt(self):
        root=moved()
        refs={"deployment/shop-pg":"origin","secret/shop-api":"api"}
        pin=dict(identity=runtime.v3_recovery.bind(root),system="42",pins=dict(singleBinding=refs))
        journal=Mock()
        journal.read.return_value=root
        with patch.object(runtime.v3_evolve,"_get",side_effect=target), \
             patch.object(runtime.v3_evolve,"source_binding",return_value=refs), \
             patch.object(runtime.v3_recovery,"source"),patch.object(runtime.v3_recovery,"verify_bound_writer"), \
             patch.object(runtime,"observe"):
            with self.assertRaises(ValueError):
                runtime_baseline.bind(None,journal,"k",dict(pin,system="other"),True)
            self.assertEqual(runtime_baseline.bind(None,journal,"k",pin,False)["fields"],["singleBinding"])
            journal.write.assert_not_called()
            journal.write.side_effect=lambda value:setattr(journal.read,"return_value",value)
            self.assertTrue(runtime_baseline.bind(None,journal,"k",pin,True)["applied"])
            self.assertFalse(runtime_baseline.bind(None,journal,"k",pin,True)["applied"])
            journal.write.assert_called_once()

    def test_readers_and_promoted_writer_inherit_reviewed_rollback(self):
        r=moved()
        tags=project_services.PAIRS["postgres"]
        r["runtimePostgres"]=tags[0]
        spec=v3_reads.manifest(r,dict(name="shop-ro-1",node=dict(name="read")),"10.0.0.10")
        self.assertEqual(spec["template"]["spec"]["initContainers"][0]["image"],tags[0])
        for role,count in (("reader1",0),("reader5",1),("postgres",1)):
            obj=dict(spec=dict(spec,replicas=count))
            self.assertEqual([op["value"] for op in project_services.edits(obj,role,tags[1])],[tags[1]]*2)
        with self.assertRaises(ValueError):
            elastic_pg.reviewed_image(dict(runtimePostgres=tags[1]+"-foreign"))

    def test_read_routes_drain_and_require_every_pinned_member_before_resuming(self):
        readers=runtime.Readers.__new__(runtime.Readers)
        readers.expected={"one":{},"two":{}}
        readers.admitted={"one":"pod1","two":"pod2"}
        readers.call,readers.r,readers.settings=Mock(),moved(),dict(maxLagBytes=128)
        readers.r["readRouteUID"]="router"
        readers.pin={"route":4}
        readers.objects=Mock()
        validate=Mock()
        with patch("v3_route.sample",side_effect=[dict(healthy=[]),dict(healthy=["one"]),
                                                  dict(healthy=["one","two"])]) as route:
            readers.drain(validate)
            self.assertEqual(route.call_args.args[2],{})
            self.assertEqual(route.call_args.kwargs["expected_route"],("router",4))
            with self.assertRaisesRegex(ValueError,"revision"):
                readers.resume(Mock(side_effect=ValueError("revision")))
            self.assertEqual(route.call_count,1)
            with self.assertRaises(ValueError):
                readers.resume(validate)
            self.assertTrue(readers.withdrawn)
            readers.resume(validate)
            self.assertFalse(readers.withdrawn)
            self.assertEqual(validate.call_count,3)
            self.assertEqual(route.call_args.args[2:],(readers.admitted,128))

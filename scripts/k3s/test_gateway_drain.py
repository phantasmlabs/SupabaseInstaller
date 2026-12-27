import copy
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time
import unittest
from unittest.mock import Mock,patch

import gateway_drain as drain
import standard_entry
from test_standard_entry import project


def sample():
    return {obj["metadata"]["labels"][standard_entry.SLOT]:obj
            for obj in standard_entry.render(project(),"haproxy:3.0","api.test",18443)
            if obj["kind"]=="ConfigMap"}


class EntryTests(unittest.TestCase):
    def setUp(self):
        f=self.front=drain.Frontends.__new__(drain.Frontends)
        f.m=Mock()
        f.m.state=dict(pending={},fronts={})
        f.m.approved=dict(b=["pod-id","container",0])
        f.m.healthy.return_value=f.m.approved["b"]
        f.root=project()
        f.maps=sample()
        self.live=copy.deepcopy(f.maps)
        for label,item in self.live.items():
            item["metadata"].update(uid=label,resourceVersion="1")
            f.m.state["fronts"][label]=dict(config=dict(uid=label,resourceVersion="1"))
        f.checked=Mock(return_value="pod/verified")
        f.activate=Mock()
        f.endpoint=Mock(return_value=True)
        f.config=lambda label:copy.deepcopy(self.live[label])
        self.history=[]
        def save():
            self.history.append(copy.deepcopy(f.m.state))
        self.save=save
        self.writes=[]
        def apply(*args,body):
            label=args[1][-1]
            ops=json.loads(body)
            self.assertEqual([op["path"] for op in ops[:-1]],
                             ["/metadata/uid","/metadata/resourceVersion","/metadata/annotations","/data"])
            item=copy.deepcopy(self.live[label])
            self.assertEqual(item["data"],ops[-2]["value"])
            item["data"]=ops[-1]["value"]
            if "--dry-run=server" not in args:
                self.writes.append(label)
                item["metadata"]["resourceVersion"]=str(int(item["metadata"]["resourceVersion"])+1)
                self.live[label]=item
            return json.dumps(item)
        f.call=Mock(side_effect=apply)

    def test_drain_only_after_all_three_frontends_and_listener_are_confirmed(self):
        f=self.front
        baseline=copy.deepcopy(f.maps)
        f.prepare()
        self.assertFalse(self.writes)
        pod={"metadata":{"uid":"pod-id"}}
        with patch.object(drain.topology,"_items",return_value=[pod]), \
             patch.object(drain.compute_nodes,"listener_idle",return_value=True) as idle:
            self.assertTrue(f.drain("b",self.save))
            idle.assert_called_once_with(f.call,pod,"gateway","20FB")
        self.assertEqual(f.m.state["pending"]["drain"],dict(disabled=["a","b","c"],slot="b",empty=True))
        self.assertEqual(self.writes,list("abc"))
        for label,cm in self.live.items():
            text=cm["data"]["haproxy.cfg"]
            self.assertIn("server b 10.0.0.2:18443 check check-ssl verify none check-sni api.test disabled",text)
            self.assertEqual(text.count(" disabled"),1)
        f.reopen("b",self.save)
        self.assertEqual(f.m.state["pending"],{})
        self.assertEqual(self.writes,list("abcabc"))
        self.assertEqual(f.maps,baseline)
        for label,cm in self.live.items():
            self.assertEqual(cm["data"],baseline[label]["data"])

    def test_busy_connections_preserve_current_gateway(self):
        f=self.front
        with patch.object(drain.topology,"_items",return_value=[{"metadata":{"uid":"pod-id"}}]), \
             patch.object(drain.compute_nodes,"listener_idle",return_value=False),patch.object(drain.time,"sleep"):
            self.assertFalse(f.drain("b",self.save))
        self.assertNotIn("empty",f.m.state["pending"]["drain"])
        f.reopen("b",self.save)
        self.assertEqual(f.m.state["pending"],{})

    def test_foreign_edit_blocks_before_second_write(self):
        self.live["b"]["metadata"]["resourceVersion"]="3"
        with self.assertRaisesRegex(ValueError,"config changed"):
            self.front.drain("b",self.save)
        self.assertEqual(self.writes,["a"])
        self.assertEqual(self.history[-1]["pending"]["drain"]["disabled"],["a"])

    def test_lost_ack_records_intent_and_never_repeats_it(self):
        f=self.front
        apply=f.call.side_effect
        def lose(*args,**kwargs):
            result=apply(*args,**kwargs)
            if "--dry-run=server" not in args:
                raise TimeoutError()
            return result
        f.call.side_effect=lose
        with self.assertRaises(TimeoutError):
            f.drain("b",self.save)
        self.assertEqual(self.history[-1]["pending"]["sending"]["front"],"a")
        self.assertEqual(self.writes,["a"])

    @unittest.skipUnless(os.environ.get("SBI_ENVOY_VALIDATE")=="1","requires local HAProxy image")
    def test_real_unprivileged_master_reloads_hold_and_original(self):
        def docker(*cmd):
            return subprocess.check_output(["docker",*cmd],timeout=20).decode().strip()
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp).resolve()
            root.chmod(0o755)
            cfg=root/"haproxy.cfg"
            source=sample()["a"]
            def write(slot):
                if cfg.exists():
                    cfg.chmod(0o644)
                cfg.write_text(drain.expected(source,slot)["data"]["haproxy.cfg"])
                cfg.chmod(0o444)
            write(None)
            cid=docker("run","-d","--rm","--pull=never","--network=none","--read-only","--cap-drop=ALL",
                       "--security-opt=no-new-privileges","--user=99:99","-e","SHOP_ENTRY_C_SERVICE_HOST=10.1.0.3",
                       "--mount","type=bind,src="+str(root)+",dst=/config,readonly",
                       "--entrypoint=haproxy","haproxy:3.0","-W","-db","-f","/config/haproxy.cfg")
            try:
                def worker():
                    return docker("exec",cid,"cat","/proc/1/task/1/children").split()
                for slot in ("b",None):
                    for _ in range(10):
                        old=worker()
                        if old:
                            break
                        time.sleep(.2)
                    self.assertTrue(old,docker("logs",cid))
                    write(slot)
                    digest=hashlib.sha256(cfg.read_bytes()).hexdigest()
                    docker("exec",cid,*drain.reload_command(digest))
                    for _ in range(8):
                        time.sleep(.2)
                        if set(worker())-set(old):
                            break
                    else:
                        self.fail("no new HAProxy worker after graceful reload")
            finally:
                docker("stop","--time=2",cid)

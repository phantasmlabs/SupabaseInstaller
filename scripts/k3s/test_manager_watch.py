import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import manager_watch as watch
import project_health


class ExternalWatch(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.folder=Path(tmp.name)
        self.op="f"*32
        self.cfg=dict(project="ha.k3s-"+self.op,incomingKey="a"*32,outgoingKey="b"*32,
                      timeoutSeconds=150,endpoint="https://example.org/webhook")
        self.probe=dict(identity=dict(name="shop",operation=self.op,namespace="lab",namespaceUID="ns",
                        keysUID="keys",cluster="cl"),host="api.example.org",probeKey="c"*32)

    def test_heartbeat_silence_and_recovery_survive_restart(self):
        path=self.folder/"receiver.json"
        watch1=watch.Receiver(self.cfg,path,100)
        def record(instance,at):
            event=dict(id="e"*32,actor="monitor",at=at,action="manager.heartbeat",outcome="alive")
            body=json.dumps(dict(project=self.cfg["project"],event=event)).encode()
            instance.receive(body,watch.sign(self.cfg["incomingKey"],body),event["id"],at)
        with self.assertRaises(ValueError):
            watch1.receive(b"{}","invalid","e"*32,110)
        record(watch1,110)
        with patch.object(watch,"send",side_effect=[False,True,True]) as send:
            watch1.tick(259)
            send.assert_not_called()
            watch1.tick(260)
            watch2=watch.Receiver(self.cfg,path,265)
            watch2.tick(265)
            record(watch2,270)
            watch2.tick(270)
            messages=[json.loads(c.args[1])["event"] for c in send.call_args_list]
            self.assertEqual(messages[0],messages[1])
            self.assertEqual([m["outcome"] for m in messages],["alert","alert","cleared"])
            self.assertFalse(watch.private(path)["down"])

    def test_receipt_is_bound_and_consumed_once(self):
        cfg=self.probe
        receipt=dict(identity=cfg["identity"],host=cfg["host"],at=100,ok=True,certificateExpires=999999)
        payload=watch.envelope(cfg,receipt)
        for bad in (payload.replace(b"true",b"false"),watch.envelope(cfg,dict(receipt,host="elsewhere.org")),
                    watch.envelope(cfg,dict(receipt,at=1)),watch.envelope(cfg,dict(receipt,at=200)),
                    watch.envelope(cfg,dict(receipt,identity=dict(cfg["identity"],keysUID="different")))):
            with self.assertRaises(ValueError):
                watch.accept(cfg,bad,self.folder,101)
        watch.accept(cfg,payload,self.folder,101)
        with self.assertRaises(ValueError):
            watch.accept(cfg,payload,self.folder,102)
        out={}
        with patch.object(project_health.cluster_join,"STARTER_STATE",self.folder), \
             patch.object(project_health.cluster_join,"_root_json",side_effect=watch.private), \
             patch.object(project_health.project_starter,"entry_binding",return_value=(cfg["host"],)), \
             patch.object(project_health.v3_recovery,"bind",return_value=cfg["identity"]):
            self.assertEqual(project_health.probe(SimpleNamespace(operation=self.op),{},102,out),"ready")
            self.assertEqual(out["externalCertificateDays"],11)
            self.assertEqual(project_health.probe(SimpleNamespace(operation=self.op),{},161),"stale")

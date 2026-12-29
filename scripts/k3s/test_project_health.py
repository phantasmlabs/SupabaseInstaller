import json
import tempfile
from pathlib import Path
from types import SimpleNamespace
from unittest import TestCase
from unittest.mock import patch

import project_health as health
import starter_controller as pair


class Health(TestCase):
    def test_controller_no_election_or_nonce_exposure(self):
        record = dict(name="shop",operation="a"*32,cluster="c",namespace="lab",keysUID="k",installed=True,
                      identity=dict(db=dict(name="a"),replicas=[dict(name="b")],
                                    starterRole="mixed",witness=dict(name="w")),
                      database=dict(failover=dict(generation=1)))
        root = dict(pairedController=dict(pair._binding(record),uid="secret"))
        state = dict(record=record,term=7,holder="b/"+"f"*32,busy=False)
        def call(*args):
            self.assertEqual(args,("get","secret/shop-controller","-o","json"))
            return json.dumps(dict(type="Opaque",metadata=dict(namespace="lab",uid="secret",
                resourceVersion="123",annotations={pair.KEY:record["operation"]}),data=pair._payload(state)))
        out = {}
        health.controller(call,root,record,out)
        self.assertEqual(out,dict(controller="recorded",holder="b",term=7))
        state["holder"] = "w/"+"f"*32
        with self.assertRaises(ValueError):
            health.controller(call,root,record,{})

    def test_external_probe_must_match_identity_host_and_time(self):
        args = SimpleNamespace(operation="a"*32)
        root = dict(operation=args.operation,name="shop",namespace="lab",keysUID="secret",
                    identity=dict(cluster="c",namespaceUID="ns"))
        data = dict(identity=health.v3_recovery.bind(root),host="api.example.test",ok=True,at=100)
        with tempfile.TemporaryDirectory() as tmp, patch.object(health.cluster_join,"STARTER_STATE",Path(tmp)), \
                patch.object(health.project_starter,"entry_binding",return_value=(data["host"],)), \
                patch.object(health.cluster_join,"_root_json",return_value=data):
            self.assertEqual(health.probe(args,root,101),"unknown")
            (Path(tmp)/("probe-"+args.operation+".json")).touch()
            self.assertEqual(health.probe(args,root,101),"ready")
            self.assertEqual(health.probe(args,root,161),"stale")
            data.update(ok=False)
            self.assertEqual(health.probe(args,root,101),"failed")
            data.update(host="other.example.test")
            with self.assertRaises(ValueError):
                health.probe(args,root,101)

    def test_bounded_rest_observation(self):
        from business_signals import rest_window
        from datetime import datetime, timezone, timedelta
        now = datetime(2026,12,25,20,12,30,tzinfo=timezone.utc)
        good = b"2026-12-25T20:12:27.016021134Z SBI_REST 10.42.0.16:3000 17 200"
        bad = b"2026-12-25T20:12:27.016021134Z SBI_REST - 3 503"
        self.assertEqual(rest_window([good,bad],now),dict(restLatencyMs=10,gatewayErrors=50))
        self.assertEqual(rest_window([good],now+timedelta(minutes=1)),{})
        self.assertEqual(rest_window([good,bad+b"invalid"],now),{})
        self.assertEqual(rest_window([b"",b""],now),{})
        self.assertEqual(rest_window([(good+b"\n")*10001],now),{})


class LiveWatch(TestCase):
    def test_only_monotonic_wal_progress_is_a_stable_observation(self):
        from copy import deepcopy
        from runtime_topology import same_observation
        armed=dict(floor="0/FF",system="37",timeline=2,container="abc",uids={"peer":"uid"},started={"peer":"t1"})
        old=dict(database=dict(failover=dict(phase="watch",armed=armed)))
        root=dict(evolution=dict(phase="complete",ha=old))
        def changed(**updates):
            candidate=deepcopy(root)
            candidate["evolution"]["ha"]["database"]["failover"]["armed"].update(updates)
            return candidate
        self.assertTrue(same_observation(root,changed(floor="1/1")))
        for change in (dict(floor="0/FE"),dict(timeline=3),dict(system="99"),dict(container="b"),
                       dict(uids={"peer":"changed"}),dict(started={"peer":"t2"})):
            self.assertFalse(same_observation(root,changed(**change)))
        self.assertFalse(same_observation(root,dict(changed(floor="1/1"),operation="other")))
        old["database"]["failover"]["failures"]=1
        self.assertFalse(same_observation(root,changed(floor="1/1")))
        self.assertEqual(armed["floor"],"0/FF")

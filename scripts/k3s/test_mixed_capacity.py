import unittest
import json
from datetime import datetime, timezone, timedelta
from unittest.mock import Mock

import mixed_capacity as mc


class CapacityTests(unittest.TestCase):
    ample=(2,.5,1024)
    both={"auth","storage"}

    def test_storage_uses_complete_queue_windows_and_capacity_limits(self):
        policy=mc.configured('{"operation":"op","replicas":{},"storageQueue":{"scaleOut":5,"scaleIn":1}}',"op")
        readings=[self.ample]*2
        self.assertEqual(policy.plan({"auth"},readings,0,5),{"auth"})
        with self.assertRaises(ValueError):
            policy.plan({"auth"},readings,20,None)
        self.assertEqual(policy.plan({"auth"},readings,40,5),{"auth"})
        self.assertEqual(policy.plan({"auth"},readings,60,5),self.both)
        for step in range(11):
            self.assertEqual(policy.plan(self.both,readings,80+20*step,0),self.both)
        self.assertEqual(policy.plan(self.both,readings,300,0),{"auth"})
        with self.assertRaises(ValueError):
            mc.Policy({"storage":2},{"scaleOut":5,"scaleIn":0})

    def test_admission(self):
        for free,expected in [(511,set()),(512,{"auth"}),(703,{"auth"}),(704,self.both)]:
            self.assertEqual(mc.Policy().plan(set(),[self.ample,(2,.25,free)],0),expected)

    def test_hot_secondary_reduces_only_after_two_then_cools(self):
        policy=mc.Policy()
        hot=[self.ample,(2,1.95,512)]
        self.assertEqual(policy.plan(self.both,hot,0),self.both)
        self.assertEqual(policy.plan(self.both,hot,20),{"auth"})
        self.assertEqual(policy.plan({"auth"},[self.ample]*2,139),{"auth"})
        self.assertEqual(policy.plan({"auth"},[self.ample]*2,140),self.both)
        self.assertEqual(policy.plan(self.both,[self.ample,(2,.2,190)],141),set())

    def test_primary_cpu_does_not_concentrate_demand(self):
        self.assertEqual(mc.Policy().plan(set(),[(2,1.98,900),self.ample],0),self.both)

    def test_stale_and_wrong_node(self):
        obj=dict(metadata=dict(name="b"),status=dict(capacity=dict(cpu="2",memory="2Gi"),conditions=[]))
        for name,seconds in [("b",90),("a",0),("b",0)]:
            ts=(datetime.now(timezone.utc)-timedelta(seconds=seconds)).isoformat()
            call=Mock(return_value=json.dumps(dict(node=dict(nodeName=name,cpu=dict(time=ts,usageNanoCores=500000000),
                                                              memory=dict(time=ts,availableBytes=1024**3)))))
            if seconds or name!="b":
                with self.assertRaises(ValueError):
                    mc.read(call,obj)
            else:
                self.assertEqual(mc.read(call,obj),self.ample)
                obj["status"]["conditions"]=[dict(type="MemoryPressure",status="True")]
                self.assertEqual(mc.read(call,obj)[2],0)

    def test_transition_freezes(self):
        call=Mock()
        for role,phase in [("standby","watch"),("mixed","route"),("mixed","fence")]:
            record=dict(identity=dict(starterRole=role),database=dict(failover=dict(phase=phase)))
            self.assertIsNone(mc.tick(call,record,mc.Policy()))
        call.assert_not_called()

    def test_authoritative_controller_read_only_and_transition_freeze(self):
        from types import SimpleNamespace
        from unittest.mock import patch
        args=SimpleNamespace(project="shop",server="10.0.0.1",cluster="k",namespace="lab",
                             operation="op",namespace_uid="ns")
        root=dict(installed=True,name="shop",namespace="lab",operation="op",
                  identity=dict(db=dict(ip=args.server,name="a"),namespaceUID="ns",cluster="k",single=True))
        with patch("checkpoint.snapshot",return_value=root),patch("cluster_join._cluster",return_value=("call",[],())) as get,patch(
                "starter_controller.Member") as member:
            self.assertIsNone(mc.current(args))
            get.assert_not_called()
            local=dict(root,identity=dict(root["identity"],starterRole="mixed"))
            root["evolution"]=dict(phase="complete",ha=local)
            self.assertEqual(mc.current(args),("call",local))
            root["pairedController"]=dict(name="shop")
            active=dict(local,generation=1)
            member.return_value.state=dict(busy=True,record=active)
            self.assertIsNone(mc.current(args))
            member.return_value.state["busy"]=False
            def report(call,source,record,out):
                out.update(controller="recorded",heartbeat=int(mc.time.time()))
            with patch("project_health.controller",side_effect=report):
                self.assertEqual(mc.current(args),("call",active))
            active["operation"]="other"
            with self.assertRaises(ValueError),patch("project_health.controller",side_effect=report):
                mc.current(args)
            member.return_value._commit.assert_not_called()

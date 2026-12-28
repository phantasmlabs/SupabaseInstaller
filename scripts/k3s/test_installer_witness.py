"""Membership, monotone observations and explicit Worker handoff tests."""
import copy
import time
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import installer_standard as standard
import installer_worker
import worker_release
from installer_host import Stop,digest


class Protected(unittest.TestCase):
    def setUp(self):
        a,b,w = self.nodes = [dict(name="n"+str(i),uid="uid"+str(i),ip="10.0.0."+str(i))
                              for i in range(1,4)]
        w["uid"]="11111111-2222-3333-4444-555555555555"
        self.live = [dict(n,control=True,ready=True) for n in self.nodes]
        layout = dict(cluster="cluster",namespaceUID="namespace",db=a)
        self.r = dict(operation="op",namespace="ns",keysUID="keys",name="app",installed=True,
            identity=dict(layout,replicas=[b],witness=None,starterRole="mixed"),
            database=dict(replication=dict(identity=dict(system="123",starter=True,cores=[b]),synchronous=True),
                          failover=dict(phase="watch",anchor=a,followers=[b],receiverNames=["standby"],generation=0)))
        self.root = dict(self.r,identity=dict(layout,single=True),evolution=dict(phase="complete",ha=self.r))
        del self.root["database"]
        self.target = dict(identity=standard.v3_recovery.bind(self.r),system="123")
        self.origin = digest(self.root)
        standard.member_check(self.root,self.r,self.target,self.live[:2])
        self.r["identity"]["witness"]=w
        self.root["pairedController"]=dict(uid="controller")
        self.state = self.r["database"]["failover"]
        self.state.update(armed=dict(system="123",uids={"standby":"uid"},started={"standby":"start"},
                                     floor="1/AB",timeline=1),failures=0)
        self.health = dict(controller="recorded",holder="n1",term=1,heartbeat=int(time.time()),
                           quorum="ready",sync=1,expected=1,writer="n1",voters=3,gateway="absent",external="ready")

    def test_only_exact_three_healthy_voters_and_one_data_receiver(self):
        standard.member_check(self.root,self.r,self.target,self.live)
        standard.health_check(self.health,"n1",True)
        for key,value in (("controller","busy"),("controller","disabled"),("term",0),("heartbeat",0),
                          ("sync",0),("expected",2),("voters",2),("quorum","unknown"),("writer","n2")):
            with self.subTest(key=key), self.assertRaises(Stop):
                standard.health_check(dict(self.health,**{key:value}),"n1",True)
        for nodes in (self.live[:2],self.live+[self.live[1]],self.live[:2]+[self.live[0]],
                      *[self.live[:2]+[dict(self.live[2],**{k:v})] for k,v in
                        (("uid","other"),("ip","10.0.0.9"),("control",False),("ready",False),("cordoned",True))]):
            with self.assertRaises(Stop):
                standard.member_check(self.root,self.r,self.target,nodes)
        for k,v in (("suspected",True),("generation",1),("failures",1),("armed",None)):
            with patch.dict(self.state,{k:v}),self.assertRaises(Stop):
                standard.member_check(self.root,self.r,self.target,self.live)

    def test_wal_only_and_no_unrelated_change(self):
        self.assertEqual(standard.pair_origin(self.root),self.origin)
        now = copy.deepcopy(self.root)
        sample = now["evolution"]["ha"]["database"]["failover"]["armed"]
        for value,expected in (("1/AC",True),("1/AA",False)):
            sample["floor"]=value
            self.assertIs(standard.stable_snapshot(self.root,now),expected)
        sample.update(floor="1/AC",timeline=2)
        self.assertFalse(standard.stable_snapshot(self.root,now))
        now["changed"]=True
        self.assertNotEqual(standard.pair_origin(now),self.origin)

    def test_transition_pin_and_records(self):
        w=self.nodes[-1]
        old={"join.json":"old","scaling.json":"unchanged"}
        records=dict(old,**{"join.json":digest(dict(phase="joined",node=w))})
        base=dict(automatic=False,journal=self.origin,records=old)
        scope=dict(journal=self.origin,projectControl={},target=self.target,baseRuntime=base)
        activation=dict(active=dict(records=old))
        service=SimpleNamespace(args=SimpleNamespace(project="shop"),layout=SimpleNamespace(root=None),local_records=lambda:records)
        with patch("checkpoint.runtime_preview") as lease, patch("cluster_join._cluster",return_value=(None,self.live,None)), \
             patch("project_health.sample",return_value=self.health),patch.object(standard,"topology_pin",return_value="new"):
            lease.return_value.__enter__.return_value.read.return_value=self.root
            def transition(uid=w["uid"]):
                return worker_release.witness_transition(service,scope,activation,uid)
            proof=transition()
            with self.assertRaises(Stop):
                transition("22222222-2222-3333-4444-555555555555")
            with patch.dict(records,{"scaling.json":"other"}),self.assertRaises(Stop):
                transition()
            with patch.dict(self.root,{"unrelated":"change"}),self.assertRaises(Stop):
                transition()
        new=dict(scope,assets="assets",revision=3,functions="code")
        worker_release.carry_witness(new,[{},dict(witness=proof)])
        actual=installer_worker.registered_runtime(SimpleNamespace(journal=dict(review=dict(runtime=base))),new)
        self.assertTrue(actual["automatic"])
        self.assertEqual(actual["records"],records)
        self.assertEqual(actual["journal"],"new")
        self.assertEqual(scope["journal"],self.origin)
        with self.assertRaises((Stop,ValueError)):
            worker_release.carry_witness(scope,[dict(witness=proof)]*2)

    def test_witness_lock_coexists_with_watch_and_blocks_runtime_writer(self):
        import fcntl
        import os
        from pathlib import Path
        import tempfile
        import worker_ledger
        with tempfile.TemporaryDirectory() as folder, patch.object(worker_ledger,"trusted",side_effect=lambda p,**kw:p):
            path = Path(folder)
            with self.assertRaises(Stop),worker_ledger.project_lock(path,protected=True):
                pass
            (path/"controller.lock").touch(mode=0o600)
            with self.assertRaises(Stop),worker_ledger.project_lock(path):
                pass
            with worker_ledger.project_lock(path,protected=True):
                fd = os.open(path,os.O_RDONLY|os.O_DIRECTORY)
                try:
                    fcntl.flock(fd,fcntl.LOCK_SH|fcntl.LOCK_NB)
                    with self.assertRaises(BlockingIOError):
                        fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB)
                finally:
                    os.close(fd)
            (path/".checkpoint.tmp").touch()
            with self.assertRaises(Stop),worker_ledger.project_lock(path,protected=True):
                pass

    def test_write_rechecks_quorum_after_review(self):
        import worker_guard
        args = SimpleNamespace(project="shop")
        with patch("checkpoint.snapshot",return_value=self.root),patch("checkpoint.runtime_preview") as lease, \
             patch("project_health.sample",return_value=dict(self.health,quorum="failed")), \
             patch.object(standard,"controller_check") as control:
            lease.return_value.__enter__.return_value.read.return_value=self.root
            with self.assertRaises(Stop):
                worker_guard.before_write(dict(journal="pin"),args,None,self.root)
            control.assert_not_called()

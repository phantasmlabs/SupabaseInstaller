import json
import unittest
from unittest.mock import Mock,patch

import core_members as m
import core_shrink as shrink
import compute
import test_ecs


class Members(unittest.TestCase):
    def setUp(self):
        self.nodes = [dict(ip="10.1.2."+str(i),name="n"+str(i),uid="uid"+str(i)) for i in (1,2,3)]
        self.initial = dict(cluster=48,peers={n["ip"]:str(i) for i,n in enumerate(self.nodes,1)})
        self.result = dict(header=dict(member_id=1,cluster_id=48),members=[
            dict(ID=i,name=n["name"],peerURLs=["https://"+n["ip"]+":2380"]) for i,n in enumerate(self.nodes,1)])

    def test_only_pinned_voters(self):
        run = lambda *args:json.dumps(self.result).encode()
        self.assertEqual(m.membership(run,self.nodes[0]),self.initial)
        with self.assertRaisesRegex(ValueError,"anchor"):
            m.membership(run,self.nodes[1])
        for key,value in (("isLearner",True),("peerURLs",["https://10.1.2.1:2380"]),("name",""),("ID",0)):
            with self.subTest(key), patch.dict(self.result["members"][2],{key:value}), self.assertRaises(ValueError):
                m.membership(run,self.nodes[0])
        for item in (dict(self.initial,cluster=33),dict(self.initial,peers={"10.1.2.1":"1"})):
            with self.assertRaisesRegex(ValueError,"membership"):
                m.validate_members(self.initial,self.nodes,item)

    def test_lost_member_removal_ack_not_replayed(self):
        job = object.__new__(shrink.Shrink)
        job.targets = self.nodes[1:]
        job.clouds = [Mock(),Mock()]
        job.anchor = self.nodes[0]
        job.healthy,job.save,job.voters = Mock(), Mock(), Mock()
        job.s = dict(remaining=2,etcd=self.initial,retiring=self.nodes[2]["uid"])
        self.result["members"].pop()
        job.run = Mock(return_value=json.dumps(self.result).encode())
        job.remove()
        job.voters.assert_called_once_with(1)
        job.save.assert_called_once_with("stop")
        self.assertEqual(job.run.call_count,1)
        self.assertEqual(job.run.call_args.args[1],["member","list"])

    def test_no_release_if_residual_node_or_failed_probe(self):
        job = object.__new__(shrink.Shrink)
        job.targets = self.nodes[1:]
        job.clouds = [Mock(),Mock()]
        job.s = dict(remaining=1)
        job.healthy = Mock()
        job.voters = Mock(return_value={"n2":self.nodes[1]})
        with self.assertRaisesRegex(ValueError,"still present"):
            job.release()
        job.voters = Mock(return_value={"n1":self.nodes[0]})
        job.verify = Mock(side_effect=ValueError("probe"))
        with self.assertRaisesRegex(ValueError,"probe"):
            job.release()
        job.clouds[0].retire.assert_not_called()

    def test_block_ordering_and_lock(self):
        pool = object.__new__(compute.Pool)
        pool.cfg = {}  # Model a non-ESS pool, so the retirement interlock is exercised.
        pool.data = dict(shrinking="active",paused=True)
        with self.assertRaisesRegex(ValueError,"retirement"):
            pool.pause(False,0)
        c = object.__new__(shrink.Shrink)
        c.s = dict(remaining=0)
        with self.assertRaisesRegex(ValueError,"slot"):
            c.target()

    def test_deletion_requires_uid_and_version(self):
        call = Mock()
        m.remove_object(call,dict(metadata=dict(uid="id",resourceVersion="rev")),"/a")
        self.assertEqual(json.loads(call.call_args.kwargs["body"])["preconditions"],dict(uid="id",resourceVersion="rev"))

    def test_block_mounted_volume_or_foreign_pod(self):
        node = dict(metadata=dict(name="host"),status={})
        with patch.object(m.compute.nodes,"_storage",side_effect=ValueError("volume")):
            with self.assertRaisesRegex(ValueError,"volume"):
                m.drained(None,node,"mine","ns")
        with patch.object(m.compute.nodes,"_storage"), patch.object(m.compute.nodes.topology,"_items",
                   return_value=[dict(metadata=dict(namespace="foreign"))]):
            with self.assertRaisesRegex(ValueError,"move"):
                m.drained(None,node,"mine","ns")


class Release(unittest.TestCase):
    def setUp(self):
        self.fake = test_ecs.ECSTest()
        self.fake.setUp()
        self.member = dict(id=test_ecs.ID,name=test_ecs.HOST,operation=test_ecs.OP,ip="10.1.2.3")
        self.calls = []
        def invoke(argv):
            self.calls.append(argv[2])
            if argv[2]=="ModifyInstanceAttribute":
                self.fake.worker["DeletionProtection"]=False
                raise TimeoutError()
            return self.fake.fake(argv)
        self.cloud = m.Retirement(test_ecs.CONFIG,test_ecs.CLUSTER,0,invoke)
        tags = self.cloud._tags(test_ecs.OP,test_ecs.HOST)
        self.fake.worker.update(DeletionProtection=True,Tags=dict(Tag=[dict(TagKey=k,TagValue=v) for k,v in tags.items()]))
        self.fake.instances = [self.fake.worker]

    def test_release_reconciles_protection_loss(self):
        self.cloud.confirm(self.member)
        with self.assertRaises(TimeoutError):
            self.cloud.retire(self.member)
        with self.assertRaisesRegex(ValueError,"protection"):
            self.cloud.confirm(self.member)
        self.assertFalse(self.cloud.retire(self.member))
        self.assertEqual(self.calls.count("ModifyInstanceAttribute"),1)
        self.assertEqual(self.calls.count("StopInstance"),1)
        self.fake.worker["Status"]="Stopped"
        self.assertFalse(self.cloud.retire(self.member))
        self.assertEqual(self.calls.count("DeleteInstance"),1)
        self.fake.instances = []
        self.assertTrue(self.cloud.retire(self.member))

    def test_identity_drift_does_not_change_protection(self):
        for key,value in (("id","i-other"),("name","sbi-"+"2"*16),("ip","10.1.2.1"),("operation","2"*32)):
            with self.subTest(key), self.assertRaises(ValueError):
                self.cloud.retire(dict(self.member,**{key:value}))
        self.assertNotIn("ModifyInstanceAttribute",self.calls)

    def test_no_unprotect_if_any_attached_data_disks(self):
        self.fake.disks.append(dict(Type="data",DeleteWithInstance=False))
        with self.assertRaisesRegex(ValueError,"disk"):
            self.cloud.retire(self.member)
        self.assertNotIn("ModifyInstanceAttribute",self.calls)


class AnchorMove(unittest.TestCase):
    def controller(self):
        c=object.__new__(shrink.core_failover.Controller)
        c.old="shop-pg-g1"
        c.owner="b"*32
        c.s=dict(anchor=dict(name="writer"),followers=[dict(name="other"),dict(name="A")],
                 armed=dict(floor="0/A",system="123",started={"shop-pg-g1-b":11,"shop-pg-g1-c":22}))
        c.rows={k:dict(recovery=True,receiver=None,paused="not paused",started=v,system="123",fsync="on",
                       receive="0/B",replay="0/B") for k,v in c.s["armed"]["started"].items()}
        c.sample=lambda name:c.rows[name]
        c.owned=Mock(return_value={"spec":{"template":{"spec":{"volumes":[{"hostPath":{
            "path":str(shrink.pg.ROOT/c.owner/"shop-pg-g1-c")}}]}}}})
        c.save=Mock()
        return c

    def test_equal_replay_may_choose_anchor(self):
        c=self.controller()
        c.elect("shop-pg-g1-c")
        self.assertEqual(c.save.call_args.kwargs["winner"],"shop-pg-g1-c")
        self.assertEqual(c.save.call_args.kwargs["leader"],dict(name="A"))
        self.assertEqual(c.save.call_args.kwargs["remaining"],[dict(name="other"),dict(name="writer")])

    def test_never_prefer_shorter_anchor(self):
        c=self.controller()
        c.rows["shop-pg-g1-b"].update(receive="0/C",replay="0/C")
        with self.assertRaisesRegex(ValueError,"longest WAL"):
            c.elect("shop-pg-g1-c")
        c.save.assert_not_called()

    def test_single_path_and_next_generation_persist_after_reexpansion(self):
        anchor=dict(name="A",uid="A",ip="10.0.0.1")
        db=dict(node=anchor,single=dict(path="/prior/primary",generation=2),
                replication=dict(synchronous=True,identity=dict(system="123",cores=[],deployment="original")))
        record=dict(database=db,name="shop",operation="a"*32)
        with self.assertRaisesRegex(ValueError,"unexpected replication topology"):
            shrink.core_failover.Controller(None,record,None)
        db["replication"]["identity"]["cores"]=[dict(name="B"),dict(name="C")]
        c=shrink.core_failover.Controller(None,record,None)
        self.assertEqual(c.s["path"],"/prior/primary")
        self.assertEqual(c.old,"shop-pg")
        self.assertEqual(c.next,"shop-pg-g3")
        db["shrink"]=dict(phase="freeze")
        with self.assertRaisesRegex(ValueError,"suspended"):
            shrink.core_failover.Controller(None,record,None)

    def test_missing_or_unbound_external_proofs_rejected(self):
        from pathlib import Path
        from tempfile import TemporaryDirectory
        with TemporaryDirectory() as work:
            path=Path(work)/"check"
            path.write_text("sample")
            with patch.object(shrink.secrets,"token_hex",return_value="expected"):
                for response in ({},{"nonce":"expected","restore":True},{"nonce":"wrong","restore":True,"objects":True},
                                 {"nonce":"expected","restore":True,"objects":1}):
                    with self.subTest(response),patch.object(shrink.subprocess,"run",return_value=Mock(
                            stdout=json.dumps(response).encode())),self.assertRaises(ValueError):
                        shrink.probe(path,dict(checks=["restore","objects"]))

class LoginBinding(unittest.TestCase):
    def test_require_verified_single_and_original_credentials(self):
        record=dict(operation="op",cluster="cluster",database=dict(node=dict(name="a",ip="10.0.0.1",uid="x"),
                    services=dict(site="https://site.example.test")))
        refs=["deployment/oauth-gateway","deployment/oauth-gateway-b","deployment/social-manager"]
        state=dict(operation="op",cluster="cluster",anchor=["a","10.0.0.1","x"],completed="single",ids={k:k for k in refs})
        def call(action,ref,*args):
            return json.dumps(dict(metadata=dict(uid=ref),spec=dict(replicas=int(ref!=refs[1])),data={}))
        with patch.object(compute.checkpoint,"snapshot",return_value=state):
            shrink.social_gate(record,"path",call)
            for changes in (dict(pending="pair"),dict(completed="pair"),dict(operation="wrong"),
                            dict(ids={**state["ids"],"secret/foo":"secret/foo:old"})):
                with self.subTest(changes),patch.dict(state,changes),self.assertRaises(ValueError):
                    shrink.social_gate(record,"path",call)

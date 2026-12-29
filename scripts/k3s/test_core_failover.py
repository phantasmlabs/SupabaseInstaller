import copy
import unittest
from unittest.mock import Mock

import core_failover as f


class Election(unittest.TestCase):
    def test_scale_conflict_rechecks_identity_and_spec(self):
        c = object.__new__(f.Controller)
        def deployment(version, uid="old", replicas=1):
            return dict(metadata=dict(uid=uid,resourceVersion=version),spec=dict(replicas=replicas))
        c.owned = Mock(return_value=deployment("2"))
        c.call = Mock(side_effect=[RuntimeError("conflict"),b"ok"])
        c.scale_down("pg",deployment("1"))
        self.assertEqual(c.call.call_args.args[-1],"--resource-version=2")
        for current,err in ((deployment("3","new",0),ValueError),(deployment("3",replicas=2),RuntimeError)):
            c.owned.return_value = current
            c.call = Mock(side_effect=RuntimeError("conflict"))
            with self.assertRaises(err):
                c.scale_down("pg",deployment("2"))
            c.call.assert_called_once()
        c.owned.return_value = deployment("4",replicas=0)
        c.call = Mock(side_effect=TimeoutError())
        c.scale_down("pg",deployment("3"))
        c.call.assert_called_once()

    def test_rejoining_node_requires_positive_replay_after_exec_reconnects(self):
        controller = object.__new__(f.Controller)
        controller.next = "shop-pg-g1"
        controller.sql = Mock(side_effect=[ValueError("kubectl exec failed"), RuntimeError("502"),
                                          TimeoutError(), "f", "", "t"])
        for expected in (False, False, False, False, False, True):
            self.assertEqual(controller.replayed("c","0/ABC"), expected)
        for name, query in (call.args for call in controller.sql.call_args_list):
            self.assertEqual(name, "shop-pg-g1-c")
            self.assertIn("pg_is_in_recovery() AND pg_last_wal_replay_lsn()>='0/ABC'", query)

    def setUp(self):
        self.armed = dict(system="123", started=dict(b=11,c=22),floor="0/100")
        self.rows = {k:dict(system="123",started=v,recovery=True,paused="not paused",receiver=None,
                            fsync="on",receive="0/FFF",replay="0/FFF") for k,v in self.armed["started"].items()}

    def test_starter_requires_explicit_pair_and_complete_replay(self):
        rows = {"b":self.rows["b"]}
        armed = dict(self.armed,started={"b":11})
        with self.assertRaises(ValueError):
            f.choose(rows,armed)
        with self.assertRaises(ValueError):
            f.choose(rows,self.armed,starter=True)
        self.assertEqual(f.choose(rows,armed,starter=True),"b")
        for change in (dict(started=12),dict(replay="0/101"),dict(receiver={}),
                       dict(paused="paused"),dict(system="999")):
            with self.subTest(change=change), self.assertRaises(ValueError):
                f.choose({"b":dict(rows["b"],**change)},armed,starter=True)

    def test_highest_durable_position_and_stable_tie(self):
        self.assertEqual(f.choose(self.rows,self.armed),"b")
        self.rows["c"].update(receive="0/1000",replay="0/1000")
        self.assertEqual(f.choose(self.rows,self.armed),"c")

    def test_never_choose_on_ambiguous_history(self):
        for change in (dict(system="999"),dict(fsync="off"),dict(receive="1/0"),dict(replay=None),
                       dict(receiver={}),dict(started=42),dict(recovery=False),dict(paused="paused"),
                       dict(replay="0/99",receive="0/99")):
            rows = copy.deepcopy(self.rows)
            rows["c"].update(change)
            with self.subTest(change=change), self.assertRaises(ValueError):
                f.choose(rows,self.armed)
        del self.rows["c"]
        with self.assertRaises(ValueError):
            f.choose(self.rows,self.armed)

    def controller(self):
        c = object.__new__(f.Controller)
        c.record = {}
        c.base = c.old = "shop-pg"
        c.next = "shop-pg-g1"
        c.journal = Mock()
        c.s = dict(armed=self.armed,selector={},phase="watch",uid="1")
        c.owned = Mock(return_value=dict(spec=dict(selector={},replicas=0),status={}))
        c.sql = Mock(side_effect=ValueError("probe failed"))
        return c

    def test_three_failures_and_cancel_on_recovery(self):
        c = self.controller()
        for phase in ("watch","watch","fence"):
            c.observe()
            self.assertEqual(c.s["phase"],phase)
        c.owned.return_value.update(spec=dict(replicas=1),status=dict(availableReplicas=1))
        c.stop = Mock()
        c.fence()
        c.stop.assert_not_called()
        self.assertEqual(c.s["phase"],"watch")

    def test_healthy_kube_status_blocks_failure_and_unknown_fence_blocks_promotion(self):
        c = self.controller()
        c.owned.return_value.update(spec=dict(replicas=1,selector={}),status=dict(availableReplicas=1))
        with self.assertRaisesRegex(ValueError,"inconclusive"):
            c.observe()
        self.assertEqual(c.s["failures"],0)
        c.s.update(fenceUID="expected",winner="b")
        c.owned.return_value.update(metadata=dict(uid="replacement"))
        c.sql.reset_mock()
        with self.assertRaisesRegex(ValueError,"fence"):
            c.promote()
        c.sql.assert_not_called()

    def test_starter_fast_path_keeps_confirmation_and_backoff(self):
        self.assertEqual(f.starter_delay("watch","watch",0),5)
        self.assertEqual(f.starter_delay("returning","returning",3),5)
        c = self.controller()
        c.starter = c.offline = True
        c.s["armed"]["container"]="pinned"
        for expected,delay in (("watch",1),("watch",1),("fence",0)):
            c.observe()
            self.assertEqual(c.s["phase"],expected)
            self.assertEqual(f.starter_delay("watch",expected,c.s["failures"]),delay)
        for current,nxt in zip(("fence","elect","promote","rebuild","replicate"),
                               ("elect","promote","rebuild","replicate","route")):
            self.assertEqual(f.starter_delay(current,nxt,3),0)

    def test_early_fence_requires_three_probes_and_verified_disconnect(self):
        c=self.controller()
        c.warm=c.starter=True
        c.transport=Mock()
        c.s["armed"]=dict(self.armed,container="x",started={c.next:11},uids={c.next:"uid"})
        old=dict(spec=dict(selector={},replicas=1),status=dict(availableReplicas=1))
        c.owned=lambda ref: dict(metadata=dict(uid="uid")) if ref.endswith(c.next) else old
        with unittest.mock.patch.object(f.time,"sleep"):
            c.sample=Mock(return_value=dict(self.rows["b"],receiver={"state":"streaming"}))
            with self.assertRaisesRegex(ValueError,"inconclusive"):
                c.observe()
            self.assertEqual(c.sql.call_count,3)
            self.assertEqual(c.s["phase"],"watch")
            c.sample.return_value=dict(self.rows["b"],replay="0/100")
            with self.assertRaisesRegex(ValueError,"WAL"):
                c.observe()
            c.sample.return_value=self.rows["b"]
            c.observe()
            self.assertEqual(c.s["phase"],"fence")
            self.assertTrue(c.s["suspected"])
            c.sample.return_value=dict(self.rows["b"],receiver={"state":"streaming"})
            c.fence()
            c.transport.assert_not_called()
            self.assertEqual(c.s["phase"],"watch")

    def test_starter_durability_gate_precedes_routing(self):
        c = self.controller()
        c.starter = True
        c.system = "123"
        c.s.update(external=True,phase="route")
        c.sql = Mock(side_effect=["123","","f"])
        with self.assertRaisesRegex(ValueError,"durability"):
            c.route()
        c.owned.assert_not_called()

    def test_starter_timeout_only_applies_to_writer_observation(self):
        c = self.controller()
        c.starter = True
        c.user = "postgres"
        c.call = Mock(return_value=b"t")
        for phase,db,expected in (("watch",c.old,4),("watch",c.next,None),("promote",c.old,None)):
            c.s["phase"] = phase
            f.Controller.sql(c,db,"SELECT true")
            self.assertEqual(c.call.call_args.kwargs.get("timeout"),expected)

    def test_route_reply_loss_is_idempotent(self):
        c = self.controller()
        c.system = "123"
        c.s.update(leader=dict(name="b"),remaining=[{},{}],generation=0,serviceUID="service",
                   newPath="/new",selector={"sbi-elastic-pg":"owner"})
        service = dict(metadata=dict(uid="service",resourceVersion="1"),spec=dict(selector={"sbi-writer":c.next}))
        c.owned = lambda ref: service if ref.startswith("service/") else dict(metadata=dict(uid="new"))
        c.get = lambda ref: dict(subsets=[dict(addresses=[dict(targetRef=dict(uid="writer-pod"))])])
        c.sql = Mock(side_effect=["123",f.ha.SYNC,"0/100","t","t"])
        c.call = Mock(return_value=b'{"items":[{"metadata":{"uid":"writer-pod"},"spec":{"nodeName":"b"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}')
        with unittest.mock.patch.object(f.ha,"verify_receivers",return_value=True):
            c.route()
        self.assertEqual(c.s["generation"],1)
        self.assertEqual(c.s["primary"],"shop-pg-g1")
        self.assertEqual(c.call.call_count,1)
        self.assertEqual(c.call.call_args.args[:2],("get","pods"))

    def test_api_fallback_checks_cluster_before_use(self):
        down = Mock(side_effect=ValueError("timeout"))
        live = Mock(side_effect=[b"ok",b'{"metadata":{"uid":"cluster"}}'])
        self.assertIs(f.available_api([down,live],"cluster"),live)
        wrong = Mock(side_effect=[b"ok",b'{"metadata":{"uid":"other"}}'])
        with self.assertRaisesRegex(ValueError,"another cluster"):
            f.available_api([wrong,live],"cluster")
        self.assertEqual(live.call_count,2)

    def test_partition_does_not_authorize_promotion(self):
        c = self.controller()
        c.offline = True
        with self.assertRaisesRegex(ValueError,"pinned"):
            c.observe()
        c.s["armed"]["container"] = "a"*64
        for phase in ("watch","watch","fence"):
            c.observe()
            self.assertEqual(c.s["phase"],phase)
        c.transport = None
        with self.assertRaisesRegex(ValueError,"independent"):
            c.fence()
        c.sql.assert_not_called()

    def test_receipt_bound_to_container_node_and_generation(self):
        record = dict(operation="a"*32,cluster="cluster")
        state = dict(generation=0,uid="deployment",anchor=dict(uid="original"),
                     path="/var/lib/sbi/elastic-pg/"+record["operation"],
                     armed=dict(container="b"*64,system="42"))
        def confirmed(node, args, script):
            return args[-1].encode()
        proof = f.core_fence.retire(confirmed,record,state)
        for change in (dict(generation=1),dict(anchor=dict(uid="other")),
                       dict(armed=dict(container="c"*64,system="42"))):
            with self.assertRaisesRegex(ValueError,"confirmation"):
                f.core_fence.retire(Mock(return_value=proof.encode()),record,dict(state,**change))
        with self.assertRaisesRegex(ValueError,"identity"):
            f.core_fence.retire(confirmed,record,dict(state,path="/tmp/unknown"))

    def test_degraded_rejoin_waits_for_original_node(self):
        c = self.controller()
        c.offline = True
        c.stop = Mock()
        c.replicate = Mock()
        c.returning()
        c.stop.assert_not_called()
        c.replicate.assert_not_called()

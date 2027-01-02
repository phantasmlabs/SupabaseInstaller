import unittest
from unittest.mock import Mock, patch

import core_failover as f


class V3Takeover(unittest.TestCase):
    def setUp(self):
        nodes = [dict(name=n,uid=n,ip="10.0.0."+str(i)) for i,n in enumerate("abc",1)]
        self.record = dict(cluster="cluster",namespace="lab",name="shop",operation="a"*32,
            identity=dict(db=nodes[0],replicas=nodes[1:],namespaceUID="ns"),
            database=dict(node=nodes[0],supabase=True,uid="keys",
                          replication=dict(uid="stream",synchronous=True,
                                           identity=dict(system="123",cores=nodes[1:],deployment="primary"))))
        c = self.c = f.Controller(Mock(), self.record, Mock(), transport=Mock())
        c.s["armed"]=dict(container="d"*64,system="123",floor="0/100",
                         started={"shop-pg-b":1,"shop-pg-c":2},uids={"shop-pg-b":"b","shop-pg-c":"c"})
        c.owned=Mock(side_effect=lambda ref: dict(metadata=dict(uid=ref[-1],resourceVersion="1"),
            spec=dict(replicas=1,selector=c.s["selector"]),status=dict(availableReplicas=1)))
        self.sample=dict(system="123",recovery=True,fsync="on",receiver=None,
                         paused="not paused",receive="0/200",replay="0/200")
        c.sample=Mock(side_effect=lambda name: dict(self.sample,started=c.s["armed"]["started"][name]))

    def test_fast_poll_only_while_verified(self):
        c=self.c
        self.assertEqual(f.poll_interval(c,"watch","watch"),1)
        self.assertEqual(f.poll_interval(c,"watch","fence"),0)
        self.assertEqual(f.poll_interval(c,"returning","returning"),5)
        c.s["armed"]=None
        self.assertEqual(f.poll_interval(c,"watch","watch"),5)

    def test_one_success_vetoes_overlapping_failure_probes(self):
        c=self.c
        c.sql=Mock(side_effect=[RuntimeError("offline"),"1"])
        self.assertFalse(c.confirm_partition())
        self.assertEqual(c.sql.call_count,2)
        c.sample.assert_not_called()
        c.transport.assert_not_called()

    def test_agent_binding_rejects_same_node_and_legacy_project(self):
        self.assertTrue(self.c.v3)
        self.assertEqual(self.c.roles,[])
        self.assertEqual(self.c.s["selector"],{"sbi-v3-database":self.record["operation"]})
        with self.assertRaises(ValueError):
            f.Controller(Mock(),dict(self.record,project="https://project.test"),Mock())
        self.record["identity"]["replicas"][1]=self.record["identity"]["db"]
        with self.assertRaises(ValueError):
            f.Controller(Mock(),self.record,Mock())

    @patch.object(f.time,"sleep")
    def test_partition_needs_both_receivers_and_cancels_on_reconnect(self,sleep):
        c=self.c
        c.sql=Mock(side_effect=RuntimeError("offline"))
        self.sample.update(receiver={"state":"streaming"})
        with self.assertRaisesRegex(ValueError,"inconclusive"):
            c.observe()
        self.sample.update(receiver=None,replay="0/180")
        with self.assertRaisesRegex(ValueError,"WAL"):
            c.observe()
        self.sample.update(replay="0/200")
        c.observe()
        self.assertTrue(c.s["suspected"])
        self.assertEqual(c.s["phase"],"fence")
        self.sample.update(receiver={"state":"streaming"})
        c.fence()
        self.assertEqual(c.s["phase"],"watch")
        c.transport.assert_not_called()

    def test_no_promotion_on_invalid_retirement(self):
        c=self.c
        c.s.update(phase="fence",suspected=True)
        c.owned.side_effect=lambda ref: dict(metadata=dict(uid="primary" if ref.endswith("pg") else ref[-1]))
        c.transport.return_value=b"unverified"
        with self.assertRaisesRegex(ValueError,"independent retirement"):
            c.fence()
        self.assertEqual(c.s["phase"],"fence")
        c.call.assert_not_called()

    def test_rebuild_preserves_new_primary_and_old_host_returns_last(self):
        c=self.c
        c.s.update(phase="replicate",external=True,leader=c.nodes[1],remaining=[c.nodes[2],c.nodes[0]])
        c.owned.side_effect=lambda ref: dict(spec=dict(clusterIP="10.43.1.2"))
        with patch.object(f.ha,"standby") as standby:
            c.replicate()
            standby.assert_called_once()
            self.assertEqual(standby.call_args.args[2],c.nodes[2])
            self.assertTrue(standby.call_args.kwargs["v3"])
            c.s.update(phase="returning",fenceUID="receipt")
            c.offline=True
            c.returning()
            standby.assert_called_once()
            c.offline=False
            c.stop=Mock()
            with patch.object(f.core_fence,"retire",return_value="wrong"),self.assertRaises(ValueError):
                c.returning()
            c.stop.assert_not_called()
            with patch.object(f.core_fence,"retire",return_value="receipt"):
                c.returning()
            self.assertEqual(standby.call_args.args[2],c.nodes[0])
            self.assertEqual(standby.call_args.args[1],"shop-pg-g1-c")
            self.assertIn("sslmode=verify-full",standby.call_args.args[5])
            self.assertEqual(c.s["phase"],"finish")

    def test_route_blocked_without_durability(self):
        self.c.sql=Mock(side_effect=["123",f.ha.SYNC,"f"])
        with self.assertRaisesRegex(ValueError,"durability"):
            self.c.route()
        self.c.call.assert_not_called()

    def test_only_longest_complete_history_can_cover_quorum_floor(self):
        armed=self.c.s["armed"]
        rows={k:self.c.sample(k) for k in armed["started"]}
        rows["shop-pg-c"].update(receive="0/90",replay="0/90")
        self.assertEqual(f.choose(rows,armed,quorum_floor=True),"shop-pg-b")
        with self.assertRaisesRegex(ValueError,"WAL"):
            f.choose(rows,armed)
        rows["shop-pg-b"].update(receive="0/99",replay="0/99")
        with self.assertRaisesRegex(ValueError,"WAL"):
            f.choose(rows,armed,quorum_floor=True)
        del rows["shop-pg-c"]
        with self.assertRaisesRegex(ValueError,"all configured"):
            f.choose(rows,armed,quorum_floor=True)

    def test_prepared_switch_does_not_reclone_surviving_receiver(self):
        state=self.c.s
        state.update(receiverNames=["shop-pg-b","shop-pg-c"], phase="replicate",
                     nextReceivers=["shop-pg-b","shop-pg-g1-c"], winner="shop-pg-c")
        c=f.Controller(Mock(),self.record,Mock())
        c.owned=Mock(side_effect=lambda ref:dict(spec=dict(clusterIP="10.43.0.1"),
                                                   metadata=dict(uid=ref[-1])))
        c.sample=self.c.sample
        c.sql=Mock()
        c.call.side_effect=RuntimeError("new service unreachable from standby")
        with self.assertRaisesRegex(RuntimeError,"unreachable"):
            c.replicate()
        self.assertEqual(state["phase"],"replicate")
        c.sql.assert_not_called()
        c.call.assert_called_once_with("exec","deployment/shop-pg-b","-c","postgres","--",
                                       "pg_isready","-q","-h","10.43.0.1","-p","5432","-t","2",timeout=6)
        c.call.side_effect=None
        with patch.object(f.ha,"standby") as standby:
            c.replicate()
            standby.assert_not_called()
        self.assertEqual(state["phase"],"route")
        self.assertEqual(c.next,"shop-pg-c")
        target,command=c.sql.call_args_list[0].args
        self.assertEqual(target,"shop-pg-b")
        self.assertIn("application_name=sbi_b sslmode=verify-full",command)
        self.assertIn("hostaddr=10.43.0.1",command)

    def test_later_term_selects_by_pinned_order_not_name_suffix(self):
        state=self.c.s
        names=["shop-pg-c","shop-pg-g1-c"]
        state.update(receiverNames=names, generation=1, phase="elect")
        state["armed"].update(uids=dict.fromkeys(names,"same"),started=dict.fromkeys(names,1))
        c=f.Controller(Mock(),self.record,Mock())
        c.owned=Mock(side_effect=lambda ref:dict(metadata=dict(uid="same"),spec=dict(template=dict(
            spec=dict(volumes=[dict(hostPath=dict(path=str(f.pg.ROOT/c.owner/ref.split("/")[-1])))])))))
        c.sample=Mock(side_effect=lambda name:dict(self.sample,started=1))
        c.elect()
        self.assertEqual(state["winner"],names[0])
        self.assertEqual(state["leader"],state["followers"][0])
        self.assertEqual(state["nextReceivers"],[names[1],"shop-pg-g2-c"])

    def test_promotion_reservation_uses_generation_not_candidate(self):
        state=self.c.s
        state.update(receiverNames=["shop-pg-b","shop-pg-c"], phase="promote",
                     winner="shop-pg-b",fenceUID="retired",flush="0/200")
        c=f.Controller(Mock(),self.record,Mock())
        c.owned=Mock(side_effect=[dict(metadata=dict(uid="retired"),status=dict(phase="Succeeded")),
                                  dict(metadata=dict(uid="b"))])
        c.guard=Mock(return_value=dict(spec=dict(replicas=0)))
        c.sample=Mock(side_effect=ValueError("inconclusive"))
        with patch.object(f.elastic_host,"create") as create, self.assertRaisesRegex(ValueError,"inconclusive"):
            c.promote()
        self.assertEqual(create.call_args.args[2],"shop-pg-g1-election")
        self.assertEqual(create.call_args.kwargs["data"]["winner"],"b")
        self.assertTrue(create.call_args.kwargs["immutable"])

    def test_candidate_boot_and_activation_scripts(self):
        import subprocess
        self.assertIn("test ! -e data/standby.signal",f.ha.V3_START)
        self.assertIn("test ! -e elected",f.ha.V3_START)
        self.assertIn("synchronous_standby_names="+f.ha.SYNC,f.ha.V3_START)
        for active in (False,True):
            self.c.open_hba("shop-pg-b",active)
            cmd = self.c.call.call_args.args
            self.assertEqual(cmd[-1],"active" if active else "elected")
            for script in [cmd[-3],f.ha.V3_START]:
                subprocess.run(["sh","-n"],input=script.encode(),check=True)

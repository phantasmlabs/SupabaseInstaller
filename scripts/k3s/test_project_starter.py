import tempfile
from pathlib import Path
from types import SimpleNamespace
import unittest
from test_supabase_sql import use_sql_fixture
from unittest.mock import Mock, patch

import project_servers as ps
import project_starter as ha
import starter_evolve


class Integration(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        use_sql_fixture(self, Path(tmp.name))
        self.args=SimpleNamespace(project="shop", cluster="cluster",namespace="lab",namespace_uid="ns",
                                  operation="a"*32,digest="b"*64,server="10.0.0.1",state=Path(tmp.name),
                                  guard_socket="guard",excluded=set())
        self.nodes=[dict(name=k,uid=k,role=role,ip="10.0.0."+str(i),ready=True)
                    for i,(k,role) in enumerate(zip("awb",("","witness","mixed")),1)]
        self.hosts=[dict(host=n["ip"],role=n["role"]) for n in self.nodes[1:]]
        self.record=dict(name="shop",namespace="lab",operation=self.args.operation,installed=True,
                         identity=dict(cluster="cluster",namespaceUID="ns",single=True,db=self.nodes[0]))
        self.service=ps.Console(self.args)

    def test_confirm_witness_requires_scoped_admission_and_live_holder(self):
        import project_node_guard as guard
        args=self.args
        anchor,witness,peer=self.nodes
        layout=dict(db=anchor, replicas=[peer], witness=witness, starterRole="mixed")
        config=dict(digest=args.digest)
        saved=dict(scope=ps.cluster_join._scope(args,config),hosts=[
            dict(host=n["ip"],role=n["role"],user="root",port=22,fingerprint="SHA256:"+n["name"]*43)
            for n in (peer,witness)])
        binding=dict(cluster=args.cluster,name=args.project,namespace=args.namespace,operation=args.operation,uid="ctrl")
        self.record.update(pairedController=binding,evolution=dict(phase="complete",
            ha=dict(identity=layout,database=dict(failover=dict(generation=0)))))
        with patch.object(ps.cluster_join,"starter_config",return_value=config), \
             patch.object(ps.cluster_join,"_root_json",side_effect=lambda path:saved if path.name=="hosts.json" else binding), \
             patch("checkpoint.runtime_preview") as preview, patch("runtime_topology.Lease") as lease, \
             patch.object(starter_evolve,"guard"),patch.object(starter_evolve,"live_witness"):
            preview.return_value.__enter__.return_value.read.return_value=self.record
            pin=lease.return_value.pin=dict(holder="a/"+ "a"*32,election=1)
            proof=guard.confirmed_witness(args,Mock(),self.nodes)
            self.assertEqual([n["uid"] for n in proof["members"]],["a","b","w"])
            lease.return_value.check.assert_called_once()
            for data,key in ((pin,"holder"),(saved["scope"],"operation"),(saved["hosts"][1],"host")):
                old=data[key]
                data[key]="10.0.0.44"
                with self.assertRaises(ValueError):
                    guard.confirmed_witness(args,Mock(),self.nodes)
                data[key]=old
            with self.assertRaises(ValueError):
                guard.confirmed_witness(args,Mock(),[anchor,dict(witness,uid="other"),peer])

    def test_preview_rechecks_role_and_pins_approval(self):
        def send(**req):
            return self.service.request(dict(self.service.binding,request=req))
        req=dict(action="plan",role="mixed",provider="ssh",host="10.0.0.3",port=22,
                 user="root",fingerprint="fp",privateKey="private")
        status=dict(phase="degraded",available=True)
        def guard(args,action,**kw):
            return status if action=="starterStatus" else True
        with patch.object(ps.cluster_join,"status",return_value=self.nodes[:2]), patch.object(
             ps.cluster_join,"_guard",side_effect=guard), patch.object(ps.cluster_join,"preview",return_value="b") as preview:
            with self.assertRaises(ps.ssh.CheckFailure):
                send(**req)
            preview.assert_not_called()
            status["phase"]="single"
            plan=send(**req)["plan"]
            self.assertEqual(plan["role"],"mixed")
            self.assertNotIn("private",self.service.path.read_text())
            apply=dict(action="apply",approval=plan["approval"],privateKey="private")
            with self.assertRaises(ValueError):
                send(**apply,role="worker")
            status["available"]=False
            with self.assertRaises(ps.ssh.CheckFailure):
                send(**apply)

    def test_evolve_only_after_admission(self):
        with patch.object(ps.cluster_join,"join",return_value=dict(uid="b")), patch.object(
                ps.cluster_join,"_guard",return_value=True) as guard:
            self.service.execute(dict(target=dict(role="mixed"),hostname="b"),"private")
            guard.assert_called_once_with(self.args,"starterStart",uid="b")
            self.assertEqual(self.service.record["phase"],"joined")
            guard.reset_mock()
            self.service.execute(dict(target=dict(role="witness"),hostname="w"),"private")
            guard.assert_not_called()
            self.service.execute(dict(target=dict(role="witness"),hostname="w",upgradePair=True),"private")
            guard.assert_called_once_with(self.args,"starterStart",uid="b")

    def test_mixed_rollout_failure_keeps_membership_without_starting_ha(self):
        node = self.nodes[2]
        with patch.object(ps.cluster_join,"join",return_value=dict(node,placementFailed=True)), patch.object(
                ps.cluster_join,"_guard") as guard:
            self.service.execute(dict(target=dict(role="mixed"),hostname="b"),"private")
            guard.assert_not_called()
        self.assertEqual(self.service.record["phase"],"failed")
        self.assertEqual(self.service.record["node"],node)

    def test_guard_rechecks_mixed_endpoints_before_freeze(self):
        import project_balance
        target = dict(db=self.nodes[0], replicas=[self.nodes[2]])
        with patch.object(ha.cluster_join,"starter_config",return_value=dict(hosts=self.hosts)), patch.object(
             ha.checkpoint,"locked") as locked, patch.object(starter_evolve,"start",
             return_value=dict(stage="preview",freeze=True,target=target)) as start, patch.object(
             project_balance,"verify_mixed",side_effect=ValueError("endpoint missing")) as verify:
            locked.return_value.__enter__.return_value.read.return_value=self.record
            with self.assertRaisesRegex(ValueError,"endpoint missing"):
                ha.start(self.args,None,self.nodes[::2],dict(action="starterStart",uid="b"))
            verify.assert_called_once_with(self.args,self.nodes[0],self.nodes[2])
            start.assert_called_once()
            self.assertTrue(start.call_args.kwargs["preview"])

    def test_live_status_never_infers_sync_from_membership(self):
        with patch.object(ha.cluster_join,"starter_config",return_value=dict(hosts=self.hosts)),patch.object(
             ha.checkpoint,"snapshot",return_value=self.record):
            self.assertFalse(ha.status(self.args,None,self.nodes)["automatic"])
            f=dict(phase="watch",anchor=self.nodes[2],armed={"floor":"1"},primary="shop-pg-g1")
            self.record["evolution"]=dict(phase="complete",ha=dict(identity={},database=dict(failover=f)))
            with patch.object(starter_evolve,"guard"),patch.object(starter_evolve,"live_witness") as lease,patch.object(starter_evolve.core_pg,"sql",return_value="1") as sql,patch.object(
                 ha.subprocess,"run",return_value=Mock(returncode=0)):
                result=ha.status(self.args,None,self.nodes)
                self.assertEqual((result["primary"],result["standby"],result["phase"]),("b","a","protected"))
                lease.side_effect=ValueError("expired")
                self.assertFalse(ha.status(self.args,None,self.nodes)["automatic"])
                lease.side_effect=None
                sql.return_value="0"
                self.assertFalse(ha.status(self.args,None,self.nodes)["automatic"])
                self.record["operation"]="other"
                with self.assertRaises(ValueError):
                    ha.status(self.args,None,self.nodes)

    def test_dynamic_pair_requires_actual_sync_before_witness(self):
        root=self.args.state
        snap=root/"db/etcd/member/snap/db"
        snap.parent.mkdir(parents=True)
        snap.touch()
        config=dict(hosts=[],autoCIDRs=["10.0.0.0/24"])
        nodes=self.nodes[::2]
        with patch.object(ha.cluster_join,"starter_config",return_value=config),patch.object(
             ha.checkpoint,"snapshot",return_value=self.record),patch.object(ha,"_state",return_value=root),patch.object(
             ha.cluster_join,"STARTER_STATE",root),patch.object(ha.cluster_join,"SERVER_TOKEN",root/"token"),patch.object(
             ha.subprocess,"run",return_value=Mock(returncode=0)) as service,patch.object(starter_evolve,"guard"),patch.object(
             starter_evolve.core_pg,"sql",return_value="0") as sql:
            info=ha.status(self.args,None,nodes[:1])
            self.assertTrue(info["available"])
            with patch.object(ps,"starter",return_value=info):
                ps.check_role(self.args,dict(role="standby"))
                with self.assertRaises(ps.ssh.CheckFailure):
                    ps.check_role(self.args,dict(role="witness"))
            config["hosts"].append(self.hosts[1])
            f=dict(phase="watch",anchor=nodes[0],armed=False,primary="shop-pg")
            self.record["evolution"]=dict(phase="complete",ha=dict(identity=dict(witness=None),database=dict(failover=f)))
            self.assertFalse(ha.status(self.args,None,nodes)["available"])
            sql.return_value="1"
            info=ha.status(self.args,None,nodes)
            self.assertEqual(info["phase"],"awaiting-witness")
            self.assertTrue(info["synchronous"])
            self.assertFalse(info["automatic"])
            with patch.object(ps,"starter",return_value=info):
                ps.check_role(self.args,dict(role="witness"))
                with self.assertRaises(ps.ssh.CheckFailure):
                    ps.check_role(self.args,dict(role="standby"))
            with patch.object(ha.checkpoint,"locked") as locked,patch.object(
                 starter_evolve,"start",return_value=dict(stage="complete")) as start:
                locked.return_value.__enter__.return_value.read.return_value=self.record
                self.assertTrue(ha.start(self.args,None,nodes,dict(action="starterStart",uid="b")))
                self.assertIsNone(start.call_args.args[3])
                enabled=[c.args[0][-1] for c in service.call_args_list if "enable" in c.args[0]]
                self.assertEqual(enabled,["sbi-mixed-capacity@"+self.args.project+".service"])

    def test_no_trust_or_wrong_uid(self):
        with patch.object(ha.cluster_join,"starter_hosts",return_value=[]):
            result=ha.status(self.args,None,self.nodes[:1])
            self.assertFalse(result["available"])
            for uid in ("wrong","b"):
                with self.assertRaises(ValueError):
                    ha.start(self.args,None,self.nodes,dict(action="starterStart",uid=uid))

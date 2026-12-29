import json
import unittest
from unittest.mock import Mock, patch

import v3_isolation as net


class Isolation(unittest.TestCase):
    def setUp(self):
        self.record = dict(name="shop",namespace="lab",operation="b"*32,identity=dict(
            starterRole="mixed",db=dict(ip="10.1.0.1"),replicas=[dict(ip="10.1.0.2")],
            witness=dict(ip="10.1.0.3")))
        self.client = "10.1.0.4"
        self.storage = ("10.1.0.5",9000)

    def test_least_privilege(self):
        plan = net.profile(self.record,self.client,self.storage)
        self.assertEqual(set(plan),{"apps","entry","edge","database","monitor","control"})
        self.assertEqual(plan["control"][0]["spec"],dict(podSelector={},policyTypes=["Ingress","Egress"]))
        edge = plan["edge"][0]["spec"]
        self.assertEqual(edge["egress"][0]["ports"],[dict(protocol=p,port=53) for p in ("UDP","TCP")])
        self.assertEqual(len(edge["egress"]),1)
        self.assertEqual(edge["ingress"][0]["ports"],[dict(protocol="TCP",port=9000)])
        self.assertNotIn("0.0.0.0/0",json.dumps(plan))
        for item in plan["database"]:
            for row in item["spec"]["ingress"]:
                self.assertTrue(all(set(peer)=={"podSelector"} for peer in row["from"]))
                self.assertNotIn("functions",json.dumps(row))

    def test_unreviewed_endpoint_or_layout(self):
        for ip in ("169.254.169.254","127.0.0.1","0.0.0.0/0","10.1.0.1"):
            with self.assertRaises(ValueError):
                net.profile(self.record,self.client,(ip,9000))
        with self.assertRaises(ValueError):
            net.profile(self.record,self.client,self.storage,dict(functions=["10.0.0.1"]))
        self.record["identity"]["witness"] = None
        with self.assertRaises(ValueError):
            net.profile(self.record,self.client,self.storage)

    @patch("v3_recovery.check")
    def test_no_adoption_or_deletion_on_drift(self,check):
        policy = net.profile(self.record,self.client,self.storage)["edge"][0]
        policy["metadata"].update(uid="original",resourceVersion="22")
        name = policy["metadata"]["name"]
        foreign = dict(policy,metadata=dict(policy["metadata"],uid="replacement"))
        call = Mock(return_value=json.dumps(dict(items=[foreign])))
        with self.assertRaises(ValueError):
            net.stage(call,self.record,[policy],{})
        with self.assertRaises(ValueError):
            net.rollback(call,self.record,{name:policy})
        self.assertEqual([item.args[0] for item in call.call_args_list],["get","get"])

    def test_wrong_controller_stops_before_policy_inventory(self):
        root = dict(evolution=dict(phase="complete",ha=dict(installed=True)))
        call = Mock()
        with patch("v3_recovery.bind",return_value={}),patch("project_health.controller",side_effect=ValueError):
            with self.assertRaises(ValueError):
                net.preview(call,root,self.client,{})
        call.assert_not_called()

    def test_only_transport_failure_restarts_readonly_audit(self):
        import v3_isolation_probe as probe
        from v3_isolation_smoke import ReadUnavailable
        with patch("time.sleep"), patch.object(net,"audit",side_effect=[ReadUnavailable(),self.storage]) as read:
            self.assertEqual(probe.audit(None,self.record),self.storage)
            self.assertEqual(read.call_count,2)
        with patch.object(net,"audit",side_effect=ValueError("identity conflict")) as read:
            with self.assertRaisesRegex(ValueError,"identity conflict"):
                probe.audit(None,self.record)
            read.assert_called_once()


class MeteringIsolation(unittest.TestCase):
    def test_full_profile_keeps_default_deny_and_only_adds_meter_paths(self):
        import demand_adapter as adapter
        from types import SimpleNamespace
        args=SimpleNamespace(project="shop",namespace="lab",operation="b"*32,cluster="c",namespace_uid="n")
        base=Isolation()
        base.setUp()
        root=dict(evolution=dict(ha=base.record))
        profile=net.profile(base.record,base.client,base.storage)
        policies={p["metadata"]["name"]:p for batch in profile.values() for p in batch}
        def call(verb,ref,*args):
            if ref=="service/kubernetes":
                return json.dumps(dict(metadata=dict(uid="s"),spec=dict(clusterIP="10.43.0.1",
                    ports=[dict(port=443,targetPort=6443)])))
            return json.dumps(dict(metadata=dict(uid="e"),subsets=[dict(addresses=[dict(ip="10.1.0.1")],
                        ports=[dict(port=6443,protocol="TCP")])]))
        node = dict(ip="10.1.0.1",control=True,ready=True)
        with patch.object(adapter.compute_nodes,"_inventory",return_value=[(node,{})]):
            plan,proof = adapter.network_plan(call,args,policies,root)
            self.assertEqual(len(plan["additions"]),5)
            self.assertFalse(any(x in json.dumps(plan["additions"]) for x in ("0.0.0.0/0","5432","6432")))
            policies["shop-isolate-rest"]["metadata"]["uid"]="replacement"
            self.assertNotEqual(adapter.network_plan(call,args,policies,root)[1],proof)
            with self.assertRaises(ValueError):
                adapter.network_plan(call,args,dict(policies,foreign={}))
            policies["shop-isolate-default"]["spec"]["ingress"]=[{}]
            with self.assertRaises(ValueError):
                adapter.network_plan(call,args,policies,root)

    def test_reviewed_backend_pair_does_not_change_gateway_egress(self):
        import demand_adapter as adapter
        from types import SimpleNamespace
        args=SimpleNamespace(project="shop",namespace="lab",operation="b"*32,cluster="c",namespace_uid="n")
        gates=[net.labels({net.gateway.LABEL:args.operation+"-"+slot}) for slot in "ab"]
        pair={}
        for role,port in net.metrics.PORTS.items():
            sources=gates+([net.labels({"sbi-v3-app":"shop-storage"})] if role=="rest" else [])
            pair["shop-isolate-"+role]=dict(spec=dict(podSelector=dict(matchLabels=net.metrics._labels("shop",role)),
                            policyTypes=["Ingress"],ingress=[net.rule("from",sources,port)]))
        api=dict(metadata=dict(uid="e"),subsets=[dict(addresses=[dict(ip="10.1.0.1")],
                 ports=[dict(port=6443,protocol="TCP")])])
        svc=dict(metadata=dict(uid="s"),spec=dict(clusterIP="10.43.0.1",ports=[dict(port=443,targetPort=6443)]))
        call=Mock(side_effect=[json.dumps(svc),json.dumps(api)])
        with patch.object(adapter.compute_nodes,"_inventory",return_value=[(dict(ip="10.1.0.1",control=True,ready=True),{})]):
            plan,_=adapter.network_plan(call,args,pair)
        self.assertEqual([x["metadata"]["name"] for x in plan["additions"]],
                         ["shop-demand-meter","shop-demand-rest","shop-demand-functions"])
        pair["shop-isolate-rest"]["spec"]["ingress"]=[{}]
        with self.assertRaises(ValueError):
            adapter.network_plan(call,args,pair)

    def test_lab_exec_preserves_file_contents(self):
        import v3_isolation_smoke as lab
        data=b"local replication postgres peer\n"
        with patch.object(lab.subprocess,"run",return_value=Mock(returncode=0,stdout=data)):
            self.assertEqual(lab.request("node",("exec","pod/pg","--","cat","/tmp/v3-hba"),None,10),data)

    def test_lab_transport_never_replays_writes_or_conflicts(self):
        import v3_isolation_smoke as lab
        from types import SimpleNamespace
        lost=SimpleNamespace(returncode=1,stderr=b"Cannot connect to the Docker daemon")
        conflict=SimpleNamespace(returncode=1,stderr=b"Conflict")
        ok=SimpleNamespace(returncode=0,stdout=b"ok")
        with patch("time.sleep"),patch.object(lab.subprocess,"run",side_effect=[lost,ok,lost,conflict]) as run:
            self.assertEqual(lab.request("node",("get","pods"),None,10),b"ok")
            with self.assertRaises(RuntimeError):
                lab.request("node",("patch","hpa"),b"[]",10)
            with self.assertRaisesRegex(RuntimeError,"Conflict"):
                lab.request("node",("get","pods"),None,10)
            self.assertEqual(run.call_count,4)

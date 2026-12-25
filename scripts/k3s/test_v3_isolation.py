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

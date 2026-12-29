import datetime
import json
import unittest

import standard_vip as vip
from test_standard_entry import project


class VIP(unittest.TestCase):
    def setUp(self):
        self.record=project()
        self.data={}
        self.address="10.0.0.9"

    def call(self,verb,ref,*args,body=None):
        if verb=="get":
            return json.dumps(self.data[ref]).encode() if ref in self.data else b""
        self.assertEqual(verb,"create")
        obj=json.loads(body)
        key=obj["kind"].lower()+"/"+obj["metadata"]["name"]
        self.assertNotIn(key,self.data)
        obj["metadata"].update(uid="uid",creationTimestamp="2026-01-01T00:00:00Z")
        if obj["kind"]=="Service":
            obj["spec"]["clusterIP"]="10.43.0.5"
        if obj["kind"]=="Deployment":
            obj["status"]=dict(readyReplicas=1)
        self.data[key]=obj
        return json.dumps(obj).encode()

    def install(self):
        vip.deploy(self.call,self.record,self.address,preview=True)
        self.assertFalse(self.data)
        op=self.record["operation"]
        self.data["service/shop-entry-c"]=dict(metadata=dict(namespace="sbi-shop",name="shop-entry-c",
            annotations={vip.OWNER:op},labels={vip.ENTRY:op}),
            spec=dict(clusterIP="10.43.0.6",selector={vip.ENTRY:op,vip.ENTRY+"-slot":"c"}))
        self.assertTrue(vip.deploy(self.call,self.record,self.address)["changed"])
        self.assertFalse(vip.deploy(self.call,self.record,self.address)["changed"])

    def test_minimal_authority(self):
        self.install()
        rule,=self.data["role/shop-vip"]["rules"]
        self.assertEqual(rule,dict(apiGroups=["coordination.k8s.io"],resources=["leases"],
                                  verbs=["get","patch"],resourceNames=["shop-vip"]))
        svc=self.data["service/shop-vip"]["spec"]
        self.assertEqual(svc["ports"],[dict(port=443,targetPort=8443)])
        self.assertEqual(svc["externalTrafficPolicy"],"Local")
        for slot in "abc":
            spec=self.data["deployment/shop-vip-"+slot]["spec"]["template"]["spec"]
            self.assertEqual(spec["containers"][0]["imagePullPolicy"],"Never")
            self.assertEqual(spec["containers"][0]["securityContext"]["capabilities"],
                             dict(drop=["ALL"],add=["NET_RAW"]))
            self.assertNotIn("volumes",spec)
            self.assertEqual(spec["serviceAccountName"],"shop-vip")

    def test_no_automatic_readdress_or_foreign_owner(self):
        self.install()
        with self.assertRaises(ValueError):
            vip.deploy(self.call,self.record,"10.0.0.8",preview=True)
        self.data["role/shop-vip"]["rules"][0]["verbs"].append("create")
        with self.assertRaises(ValueError):
            vip.deploy(self.call,self.record,self.address)

    def test_stale_or_missing_holder_never_ready(self):
        self.install()
        spec=self.data["lease/shop-vip"]["spec"]
        def ready():
            return vip.status(self.call,self.record,self.address)["phase"]=="ready"
        self.assertFalse(ready())
        spec.update(holderIdentity="node3/pod",renewTime="2022-01-01T10:00:00Z")
        self.assertFalse(ready())
        spec["renewTime"]=datetime.datetime.now(datetime.timezone.utc).isoformat()
        self.assertTrue(ready())
        spec["holderIdentity"]="node5/pod"
        self.assertFalse(ready())

    def test_missing_agent_requires_repair_despite_fresh_lease(self):
        self.install()
        self.data["lease/shop-vip"]["spec"].update(holderIdentity="node3/pod",
                renewTime=datetime.datetime.now(datetime.timezone.utc).isoformat())
        self.assertEqual(vip.status(self.call,self.record,self.address)["phase"],"ready")
        del self.data["deployment/shop-vip-b"]
        self.assertEqual(vip.status(self.call,self.record,self.address)["phase"],"degraded")
        self.assertTrue(vip.deploy(self.call,self.record,self.address)["changed"])
        self.assertEqual(vip.status(self.call,self.record,self.address)["phase"],"ready")

    def test_reject_invalid_addresses(self):
        for address in ("10.0.0.1","224.0.0.8","127.0.0.1","169.254.169.254","0.0.0.0"):
            with self.assertRaises(ValueError):
                vip.deploy(self.call,self.record,address)
        self.assertFalse(self.data)

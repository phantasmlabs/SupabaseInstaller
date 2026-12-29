import json
import unittest
from copy import deepcopy
from unittest.mock import patch

import v3_relocate


class RealtimeHandoff(unittest.TestCase):
    def setUp(self):
        a = dict(name="a", uid="u-a", ip="10.0.0.1")
        b = dict(name="b", uid="u-b", ip="10.0.0.2")
        self.record = dict(name="shop", identity=dict(db=a, replicas=[b], cidr="10.42.0.0/24",
            replicationHBA=["hostssl replication sbi_stream 10.42.1.0/24 scram-sha-256"], witness={"name":"c"}, starterRole="mixed"))
        self.s = dict(anchor=a, leader=b, phase="finish", fenceUID="f", serviceUID="pg")
        self.next, self.base = "shop-pg-b", "shop-pg"
        self.key = "supabase-manager.io/writer"
        labels = {"sbi-v3-app":"shop-realtime"}
        self.spec = dict(replicas=1, strategy={"type":"Recreate"}, selector=dict(matchLabels=labels),
                         template=dict(metadata=dict(labels=labels, annotations={"keep":"yes"}),spec=dict(nodeName="a")))
        self.resources = {
            "deployment/shop-realtime": dict(metadata=dict(uid="dep", resourceVersion="1"), spec=self.spec),
            "service/shop-realtime": dict(metadata=dict(uid="rt"), spec=dict(selector=labels)),
            "service/shop-pg": dict(metadata=dict(uid="pg"), spec=dict(selector={"sbi-writer":self.next})),
        }
        self.rule=dict(name="RULES",value="hostssl postgres supabase_admin 10.42.1.0/24 scram-sha-256")
        db=dict(name="postgres",env=[self.rule])
        self.resources["deployment/"+self.next]=dict(spec=dict(template=dict(spec=dict(containers=[db]))))
        for host in (a,b):
            self.resources["node/"+host["name"]] = dict(metadata=dict(uid=host["uid"]),
                                                       status=dict(conditions=[dict(type="Ready",status="True")]))
        self.patches = 0
        self.lose_reply = False
        self.rollout()
        tenant = patch("v3_apps.wait_tenant")
        self.tenant = tenant.start()
        self.addCleanup(tenant.stop)

    def rollout(self):
        pod = deepcopy(self.spec["template"])
        pod["metadata"]["uid"] = "pod-"+str(self.patches)
        pod["status"] = dict(conditions=[dict(type="Ready",status="True")])
        self.pods = [pod]
        address = dict(targetRef=dict(uid=pod["metadata"]["uid"]))
        self.resources["endpoints/shop-realtime"] = dict(subsets=[dict(addresses=[address])])

    def get(self, ref):
        return deepcopy(self.resources[ref])

    owned = get

    def wait(self, check):
        if not check():
            raise TimeoutError

    def call(self, *args):
        if args[0] == "get":
            self.assertEqual(args[1:],("pods","-l","sbi-v3-app=shop-realtime","-o","json"))
            return json.dumps(dict(items=self.pods))
        self.assertEqual(args[:4],("patch","deployment/shop-realtime","--type=json","-p"))
        cas, move, mark = json.loads(args[4])
        self.assertEqual(cas,dict(op="test",path="/metadata/resourceVersion",value="1"))
        self.assertEqual(move["path"],"/spec/template/spec/nodeName")
        self.assertEqual(mark["path"],"/spec/template/metadata/annotations")
        self.spec["template"]["spec"]["nodeName"] = move["value"]
        self.spec["template"]["metadata"]["annotations"] = mark["value"]
        self.patches += 1
        self.rollout()
        if self.lose_reply:
            raise TimeoutError

    def test_lost_reply_and_reverse_election(self):
        self.lose_reply = True
        with self.assertRaises(TimeoutError):
            v3_relocate.realtime(self)
        self.lose_reply = False
        v3_relocate.realtime(self)
        self.assertEqual(self.patches, 1)
        self.assertEqual(self.pods[0]["spec"]["nodeName"],"b")
        self.assertEqual(self.pods[0]["metadata"]["annotations"],{"keep":"yes",self.key:self.next})
        self.s["leader"], self.s["anchor"] = self.s["anchor"], self.s["leader"]
        self.next = "shop-pg-g2-b"
        self.resources["service/shop-pg"]["spec"]["selector"]["sbi-writer"] = self.next
        v3_relocate.realtime(self)
        self.assertEqual(self.patches, 2)
        self.assertEqual(self.pods[0]["spec"]["nodeName"],"a")
        self.assertEqual(self.tenant.call_count, 2)

    def test_old_hba_preserves_existing_seat_and_unknown_network_is_rejected(self):
        self.rule["value"]="hostssl postgres supabase_admin 10.42.2.0/24 scram-sha-256"
        with self.assertRaises(ValueError):
            v3_relocate.realtime(self)
        self.rule["value"]="hostssl postgres supabase_admin 10.42.0.0/24 scram-sha-256"
        v3_relocate.realtime(self)
        self.assertEqual(self.pods[0]["spec"]["nodeName"],"a")

    def test_fail_closed(self):
        for obj,key,value in ((self.s,"phase","watch"), (self.s,"fenceUID",None),
                (self.spec,"replicas",2), (self.spec["strategy"],"type","RollingUpdate"),
                (self.resources["node/a"]["status"],"conditions",[]),
                (self.resources["node/b"]["metadata"],"uid","replaced"),
                (self.resources["service/shop-pg"]["spec"],"selector",{}),
                (self.spec["template"]["spec"],"nodeName","c")):
            with self.subTest(key=key), patch.dict(obj,{key:value}), self.assertRaises(ValueError):
                v3_relocate.realtime(self)
        self.pods *= 2
        with self.assertRaises(ValueError):
            v3_relocate.realtime(self)
        self.assertEqual(self.patches, 0)

    def test_ready_requires_unique_live_endpoint_and_healthy_tenant(self):
        self.tenant.side_effect = TimeoutError
        with self.assertRaises(TimeoutError):
            v3_relocate.realtime(self)
        self.tenant.side_effect = None
        self.resources["endpoints/shop-realtime"]["subsets"][0]["addresses"] *= 2
        with self.assertRaises(TimeoutError):
            v3_relocate.realtime(self)
        self.assertEqual(self.patches, 1)

import json
import unittest

import standard_havip as vip
import standard_havip_service as svc
from test_standard_entry import project


class HaVip(unittest.TestCase):
    def setUp(self):
        self.record = project()
        self.data = {}
        self.address = "10.0.0.9"

    def call(self, verb, ref, *args, body=None):
        if verb == "get":
            if args[-1] == "name":
                return b"exists" if any(r in self.data for r in (ref, *args)) else b""
            return json.dumps(self.data[ref]).encode() if ref in self.data else b""
        self.assertEqual(verb, "create")
        obj = json.loads(body)
        key = obj["kind"].lower()+"/"+obj["metadata"]["name"]
        self.assertNotIn(key, self.data)
        obj["metadata"].update(generation=1, creationTimestamp="2022-01-01T00:00:00Z")
        if obj["kind"] == "Service":
            obj["spec"]["clusterIP"] = "10.43.0.5" if key.endswith("-h") else "10.43.0.7"
        else:
            obj["status"] = dict(observedGeneration=1, replicas=1)
        self.data[key] = obj
        return json.dumps(obj).encode()

    def install(self):
        svc.deploy(self.call, self.record, self.address, preview=True)
        self.assertFalse(self.data)
        svc.deploy(self.call, self.record, self.address)
        self.assertEqual(len(self.data), 5)
        self.assertFalse(vip.deploy(self.call, self.record, self.address)["changed"])

    def test_bound_peers_and_privileges(self):
        self.install()
        ids = set()
        for slot, priority in zip("abc", ("120","100","150")):
            spec = self.data["deployment/shop-havip-"+slot]["spec"]
            self.assertEqual(spec["strategy"]["type"], "Recreate")
            pod = spec["template"]["spec"]
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertTrue(pod["hostNetwork"])
            self.assertNotIn(vip.ENTRY, spec["template"]["metadata"]["labels"])
            container, = pod["containers"]
            env = {e["name"]: e["value"] for e in container["env"]}
            self.assertEqual(env["PRIORITY"], priority)
            self.assertEqual({env[k] for k in ("NODE_IP","PEER1","PEER2")},
                             {"10.0.0.1","10.0.0.2","10.0.0.3"})
            self.assertEqual(env["LOCAL_CHECK"], "10.43.0.5")
            ids.add(env["VRID"])
        self.assertEqual(len(ids), 1)

    def test_holder_unique_and_current(self):
        self.install()
        def status():
            return vip.status(self.call, self.record, self.address)
        self.assertEqual(status()["phase"], "degraded")
        a, b, c = [self.data["deployment/shop-havip-"+s]["status"] for s in "abc"]
        c["readyReplicas"] = 1
        self.assertEqual(status()["holder"], "node3")
        a["readyReplicas"] = 1
        self.assertEqual(status()["phase"], "degraded")
        c["readyReplicas"] = 0
        self.assertEqual(status()["holder"], "node1")
        b["observedGeneration"] = 0
        self.assertEqual(status()["phase"], "degraded")

    def test_no_l2_or_foreign_overwrite(self):
        for ref in ("lease/shop-vip", "deployment/shop-vip-b", "service/shop-vip"):
            self.data = {ref: {}}
            with self.assertRaises(ValueError):
                svc.deploy(self.call, self.record, self.address)
            self.assertEqual(list(self.data), [ref])
        self.data.clear()
        self.install()
        del self.data["deployment/shop-havip-a"]
        c = self.data["deployment/shop-havip-c"]
        c["metadata"]["annotations"][vip.OWNER] = "foreign"
        with self.assertRaises(ValueError):
            svc.deploy(self.call, self.record, self.address)
        self.assertNotIn("deployment/shop-havip-a", self.data)

    def test_reject_public_or_node_address(self):
        for address in ("10.0.0.1","127.0.0.1","169.254.169.254","8.8.8.8","0.0.0.0"):
            with self.assertRaises(ValueError):
                svc.deploy(self.call, self.record, address)
        self.assertFalse(self.data)


if __name__ == "__main__":
    unittest.main()

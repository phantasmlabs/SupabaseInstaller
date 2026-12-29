import json
import unittest
from unittest.mock import patch

import autoscale as auto
import evolve
import release
import topology
import workloads


class ControllerTest(unittest.TestCase):
    def setUp(self):
        self.objects = {}
        self.manifest = workloads.render("lab", "shop", "creds", pool=4)
        for obj in json.loads(json.dumps(self.manifest))["items"]:
            ref = obj["kind"].lower()+"/"+obj["metadata"]["name"]
            obj["metadata"].update(uid=ref, resourceVersion="1", annotations={"existing": "keep"})
            self.objects[ref] = obj
        self.objects["namespace/lab"] = {"metadata": {"uid": "lab-id"}}

    def cluster(self, verb, ref, *args, body=None):
        if verb == "get":
            if ref == "secret/creds":
                return b"PGRST_DB_URI PGRST_JWT_SECRET pg-ca.crt"
            if ref == "--raw":
                return json.dumps({"data": {"result": self.samples}})
            return json.dumps(self.objects[ref])
        if verb == "rollout":
            return b""
        self.assertEqual(verb, "patch")
        obj = self.objects[ref]
        ops = json.loads(body)
        self.assertEqual([item["op"] for item in ops[:2]], ["test", "test"])
        for op in ops:
            path = [key.replace("~1", "/") for key in op["path"].split("/")[1:]]
            current = obj
            for key in path[:-1]:
                current = current[int(key)] if isinstance(current, list) else current[key]
            if op["op"] == "test":
                self.assertEqual(current[path[-1]], op["value"])
            elif op["op"] == "remove":
                del current[path[-1]]
            else:
                current[path[-1]] = op["value"]
        return b""

    def test_partial_activation_resume_and_restore(self):
        for role in auto.metrics.PORTS:
            auto.claim(self.cluster, "shop", role, True)
        auto.route(self.cluster, "shop", "rest", True)
        with self.assertRaisesRegex(ValueError, "disable"):
            release.publish(self.manifest, "creds", self.cluster)
        with self.assertRaisesRegex(ValueError, "disable"):
            evolve.fetch(self.cluster, "lab", "shop")
        for role in auto.metrics.PORTS:
            auto.claim(self.cluster, "shop", role, True)
            auto.route(self.cluster, "shop", role, True)
            self.assertEqual(auto.binding(self.cluster, "shop", role)[2:], (True, True))
        with patch.object(auto.scaling, "controllers", return_value=[]):
            auto.disable(self.cluster, "lab", "shop")
        for role in auto.metrics.PORTS:
            dep, svc, locked, routed = auto.binding(self.cluster, "shop", role)
            self.assertFalse(locked or routed)
            self.assertEqual(dep["metadata"]["annotations"], {"existing": "keep"})
            self.assertEqual(svc["spec"]["ports"][0]["targetPort"], "http")

    def test_service_replacement_fails_closed(self):
        auto.claim(self.cluster, "shop", "rest", True)
        self.objects["service/shop-rest"]["metadata"]["uid"] = "new"
        with self.assertRaisesRegex(ValueError, "identity"):
            auto.route(self.cluster, "shop", "rest", True)

    def test_unowned_route_and_foreign_service(self):
        with self.assertRaisesRegex(ValueError, "lock"):
            auto.route(self.cluster, "shop", "rest", True)
        self.objects["service/shop-rest"]["spec"]["selector"] = {topology.INSTANCE: "other"}
        with self.assertRaisesRegex(ValueError, "foreign"):
            auto.claim(self.cluster, "shop", "rest", True)

    def test_missing_and_zero_are_distinct(self):
        for self.samples in ([], [{"value": [1, "NaN"]}], [{"value": [1, "0"]}] * 2):
            with self.assertRaises(ValueError):
                auto.signals(self.cluster, "lab", "shop")
        self.samples = [{"value": [1, "0"]}]
        self.assertEqual(auto.signals(self.cluster, "lab", "shop"), {"rest": 0, "functions": 0})


if __name__ == "__main__":
    unittest.main()

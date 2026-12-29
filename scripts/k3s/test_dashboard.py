import hashlib
import json
from pathlib import Path
import tempfile
import unittest
import dashboard
import test_capacity
import test_compute_nodes


class DashboardTest(unittest.TestCase):
    def setUp(self):
        self.app = test_capacity.CapacityTest()
        self.app.setUp()
        worker = test_compute_nodes.WorkerTest()
        worker.setUp()
        self.app.objects["nodes"] = {"items":worker.nodes}
        self.app.objects["namespace/kube-system"] = {"metadata":{"uid":"lab-id"}}

    def test_snapshot(self):
        self.app.pending("0/1 nodes are available: 1 Insufficient cpu.")
        policy = dict(cluster="lab-id", minNodes=1, maxNodes=3, workers=[])
        pool = dict(identity=hashlib.sha256(json.dumps(policy, sort_keys=True).encode()).hexdigest(),
                    name="shop", namespace="lab", pending={"action":"draining","token":"secret"},
                    reserved=0, month="", events=[dict(at=100, action="parked", name="worker-a")])
        db = dict(plan=dict(pool="shop", directory="secret"), primary="shop-a", replicas=["shop-b"],
                  phase="rebuild", failures=1, events=[dict(at=200, action="promoted",node="shop-a")])
        args = self.app.call, "lab", "shop", policy, pool, db
        record = dashboard.collect(*args, "shop")
        self.assertEqual(record["services"][0]["rps"], 261)
        self.assertEqual(record["connections"], dict(required=108,pool=8,budget=120))
        self.assertEqual(record["events"][0]["source"], "database")
        self.assertEqual(record["compute"]["pending"], "draining")
        self.assertTrue(record["nodes"][0]["ready"])
        with tempfile.TemporaryDirectory() as folder:
            dashboard.publish(Path(folder), record)
            data = (Path(folder)/"status.json").read_text()
            self.assertNotIn("secret",data)
            self.assertNotIn("10.0.0.4",data)
            self.assertEqual(json.loads(data),record)
        with self.assertRaises(ValueError):
            dashboard.collect(*args, "other")
        pool["name"]="other"
        with self.assertRaises(ValueError):
            dashboard.collect(*args, "shop")

    def test_missing_metrics(self):
        self.app.rps["rest"] = -1
        r = dashboard.collect(self.app.call, "lab", "shop")
        self.assertEqual(r["signal"], "hold")
        self.assertIsNone(r["services"][0]["rps"])

    def test_running_placements(self):
        labels = {"app.kubernetes.io/instance":"shop","app.kubernetes.io/component":"rest",
                  "app.kubernetes.io/managed-by":"supabase-manager"}
        def pod(uid, ready, **meta):
            return dict(metadata=dict(uid=uid, namespace="lab", labels=labels, **meta),
                        spec=dict(nodeName="node-a"), status=dict(phase="Running", containerStatuses=[
                            dict(name="rest", ready=ready, state=dict(running={})),
                            dict(name="sidecar", ready=True, state=dict(running={}))]))
        self.app.objects["pods"] = dict(items=[pod("1", True),pod("2", False),pod("3", True,deletionTimestamp="now")])
        nodes = [dict(name="node-a"),dict(name="node-b")]
        dashboard.placements(self.app.call, "lab", "shop", nodes)
        self.assertEqual(nodes[0]["workloads"], [dict(role="rest", ready=1, running=2)])
        self.assertEqual(nodes[1]["workloads"], [])

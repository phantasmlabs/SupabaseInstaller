import json
import unittest
from copy import deepcopy
from itertools import permutations

import topology
import workloads


def ready():
    return {"conditions": [{"type": "Ready", "status": "True"}]}


def node(name, zone="", server=False):
    labels = {"kubernetes.io/os": "linux", topology.HOST: name, topology.ZONE: zone}
    if server:
        labels[topology.CONTROL[0]] = "true"
    return {"metadata": {"name": name, "uid": "id-" + name, "labels": labels},
            "spec": {}, "status": ready()}


def pod(name, component):
    labels = {topology.COMPONENT: component, topology.INSTANCE: "shop", topology.MANAGER: "supabase-manager"}
    return {"metadata": {"labels": labels}, "spec": {"nodeName": name},
            "status": dict(ready(), phase="Running")}


class TopologyTest(unittest.TestCase):
    def setUp(self):
        self.nodes = [node("a", "east", True)]
        self.pods = []

    def call(self, *args, body=None):
        self.assertIsNone(body)
        if args == ("get", "nodes", "-o", "json"):
            return json.dumps({"items": self.nodes}).encode()
        self.assertEqual(args, ("get", "pods", "-l", "app.kubernetes.io/instance=shop,"
                                "app.kubernetes.io/managed-by=supabase-manager", "-o", "json"))
        return json.dumps({"items": self.pods}).encode()

    def test_grow_then_block_downgrade(self):
        one = topology.plan(self.call, 1, 8, 18)
        self.nodes += [node("b", "west")]
        two = topology.plan(self.call, 2, 8, 36, one)
        self.nodes += [node("c", "east", True), node("d", "north", True)]
        three = topology.plan(self.call, 3, 8, 54, two)
        self.assertEqual(three["nodes"], ["a", "b", "d"])
        self.assertEqual(three["controlPlane"], ["a", "c", "d"])
        topology.recheck(self.call, three)
        with self.assertRaisesRegex(ValueError, "downsizing"):
            topology.plan(self.call, 2, 8, 54, three)
        with self.assertRaisesRegex(ValueError, "pool separately"):
            topology.plan(self.call, 3, 4, 54, three)
        self.nodes[2]["metadata"]["labels"].pop(topology.CONTROL[0])
        with self.assertRaisesRegex(ValueError, "control-plane"):
            topology.plan(self.call, 3, 8, 54, three)

    def test_order_independent_placement_prefers_workers_then_unused_zones(self):
        self.nodes += [node("c", "north", True), node("e", "east"), node("f", "east")]
        baseline = topology.plan(self.call, 2, 8, 36)
        self.assertEqual(baseline["nodes"], ["e", "c"])
        for nodes in permutations(self.nodes):
            self.nodes = nodes
            self.assertEqual(json.dumps(topology.plan(self.call, 2, 8, 36)), json.dumps(baseline))

    def test_insufficient_or_unusable_nodes(self):
        not_ready = node("b")
        not_ready["status"] = {}
        self.nodes.append(not_ready)
        for effect in ("NoExecute", "NoSchedule"):
            tainted = node("t" + effect.lower())
            tainted["spec"]["taints"] = [{"key": "reserved", "effect": effect}]
            self.nodes.append(tainted)
        disabled = node("c")
        disabled["spec"]["unschedulable"] = True
        duplicate = node("d")
        duplicate["metadata"]["labels"][topology.HOST] = "a"
        windows = node("e")
        windows["metadata"]["labels"]["kubernetes.io/os"] = "windows"
        self.nodes += [disabled, duplicate, windows]
        with self.assertRaisesRegex(ValueError, "not enough"):
            topology.plan(self.call, 2, 8, 36)
        self.nodes[0]["status"] = {}
        with self.assertRaisesRegex(ValueError, "control-plane"):
            topology.plan(self.call, 1, 8, 18)

    def test_replacement_and_cordon_rejected(self):
        self.nodes.append(node("b"))
        pinned = topology.plan(self.call, 2, 8, 36)
        self.nodes.append(node("aa"))
        topology.recheck(self.call, pinned)
        self.nodes[1]["metadata"]["uid"] = "other"
        with self.assertRaisesRegex(ValueError, "replaced"):
            topology.recheck(self.call, pinned)
        self.nodes[1] = node("b")
        self.nodes[1]["spec"]["unschedulable"] = True
        with self.assertRaisesRegex(ValueError, "schedulable"):
            topology.plan(self.call, 3, 8, 54, pinned)
        self.nodes[1] = node("b", "new-zone")
        with self.assertRaisesRegex(ValueError, "domains"):
            topology.recheck(self.call, pinned)

    def test_overlap_budget_includes_notifications(self):
        for args in [(1, 8, 17), (0, 1, 20), (1, True, 20), (True, 1, 20), (1, 1, 4.0), (101, 1, 500)]:
            with self.subTest(args=args), self.assertRaises(ValueError):
                topology.plan(self.call, *args)

    def test_render_does_not_modify_rollback_and_spreads_each_revision(self):
        self.nodes.append(node("b"))
        pinned = topology.plan(self.call, 2, 8, 36)
        manifest = workloads.render("demo", "shop", "v1")
        old = deepcopy(manifest)
        desired = topology.place(manifest, pinned)
        self.assertEqual(manifest, old)
        for item, original in zip(desired["items"], old["items"]):
            if item["kind"] != "Deployment":
                self.assertEqual(item, original)
                continue
            spec = item["spec"]
            self.assertEqual(spec["replicas"], 2)
            template = spec["template"]["spec"]
            affinity = template["affinity"]["nodeAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]
            self.assertEqual([t["matchFields"][0]["values"][0] for t in affinity["nodeSelectorTerms"]],
                             pinned["nodes"])
            spread = template["topologySpreadConstraints"][0]
            self.assertEqual(spread["whenUnsatisfiable"], "DoNotSchedule")
            self.assertEqual(spread["minDomains"], 2)
            self.assertEqual(spread["matchLabelKeys"], ["pod-template-hash"])

    def test_verify_live_pod_placement(self):
        self.nodes.append(node("b"))
        pinned = topology.plan(self.call, 2, 8, 36)
        self.pods = [pod(host, c) for c in ("rest", "functions") for host in ("a", "b")]
        draining = pod("a", "rest")
        draining["metadata"]["deletionTimestamp"] = "2026-12-16T00:00:00Z"
        self.pods.append(draining)
        topology.verify(self.call, "shop", pinned)
        self.pods[0]["spec"]["nodeName"] = "b"
        with self.assertRaisesRegex(ValueError, "rest placement"):
            topology.verify(self.call, "shop", pinned)
        self.pods[0] = pod("a", "rest")
        self.pods[2]["status"]["phase"] = "Failed"
        with self.assertRaisesRegex(ValueError, "not Ready"):
            topology.verify(self.call, "shop", pinned)
        del self.pods[2]
        with self.assertRaisesRegex(ValueError, "functions placement"):
            topology.verify(self.call, "shop", pinned)


if __name__ == "__main__":
    unittest.main()

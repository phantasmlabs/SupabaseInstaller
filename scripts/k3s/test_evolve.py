import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest

import checkpoint
import evolve
import topology
import workloads
from test_topology import node, pod


class EvolutionTest(unittest.TestCase):
    def setUp(self):
        d = TemporaryDirectory()
        self.addCleanup(d.cleanup)
        self.args = SimpleNamespace(state=Path(d.name)/"one", namespace="test", name="shop", target=2, budget=36)
        self.nodes = [node("a", server=True), node("b"), node("c")]
        self.objects = {"namespace/test": {"metadata": {"uid": "ns"}}}
        self.fail = None
        self.mutations = []
        self.during = None
        for item in json.loads(json.dumps(workloads.render("test", "shop", "db")))["items"]:
            ref = item["kind"].lower()+"/"+item["metadata"]["name"]
            item["metadata"].update(uid=ref, generation=1, resourceVersion="1", annotations={})
            self.objects[ref] = item
            if item["kind"] == "Deployment":
                self.roll(item)

    def roll(self, obj):
        count = obj["spec"]["replicas"]
        obj["status"] = dict(observedGeneration=obj["metadata"]["generation"],
                             replicas=count, updatedReplicas=count, availableReplicas=count)

    def call(self, *args, body=None):
        verb, ref = args[:2]
        if verb == "get":
            if ref == "nodes":
                return json.dumps({"items": self.nodes})
            if ref == "pods":
                return json.dumps({"items": [pod(n, c) for n in self.selected for c in evolve.COMPONENTS]})
            return json.dumps(self.objects[ref])
        if verb == "rollout":
            self.roll(self.objects[args[2]])
            return b""
        self.assertEqual(verb, "patch")
        obj = self.objects[ref]
        if self.fail and ref.endswith("functions"):
            exc, self.fail = self.fail, None
            raise exc
        self.mutations.append(ref)
        ops = json.loads(body)
        self.assertEqual([op["op"] for op in ops[:2]], ["test", "test"])
        for op in ops:
            path = [key.replace("~1", "/") for key in op["path"].split("/")[1:]]
            cur = obj
            for key in path[:-1]:
                cur = cur[int(key)] if isinstance(cur, list) else cur[key]
            key = path[-1]
            if op["op"] == "test":
                self.assertEqual(cur[key], op["value"])
            elif op["op"] == "remove":
                del cur[key]
            else:
                cur[key] = op["value"]
        obj["metadata"]["generation"] += 1
        self.during = checkpoint.snapshot(self.args.state)["phase"]
        return b""

    def execute(self, action):
        self.args.action = action
        with checkpoint.locked(self.args.state) as state:
            result = evolve.run(self.call, state, self.args)
        self.selected = result["plan"]["nodes"]
        return result["phase"]

    def test_expand_resume_and_revert(self):
        self.assertEqual(self.execute("plan"), "planned")
        self.fail = KeyboardInterrupt()
        with self.assertRaises(KeyboardInterrupt):
            self.execute("apply")
        self.assertEqual(self.during, "expanding")
        self.assertEqual(self.execute("resume"), "expanded")
        self.assertEqual(self.execute("resume"), "expanded")
        self.assertEqual(len(self.mutations), 2)
        self.assertEqual(self.execute("rollback"), "reverted")
        self.assertEqual(len(self.mutations), 4)
        self.assertEqual(self.execute("rollback"), "reverted")
        for dep in evolve.fetch(self.call, "test", "shop")[1]:
            self.assertIsNone(evolve.layout(dep)["affinity"])
            self.assertEqual(dep["spec"]["replicas"], 1)

    def test_failure_reverts_only_modified_resource(self):
        self.execute("plan")
        self.fail = ValueError("rejected")
        with self.assertRaisesRegex(ValueError, "original placement restored"):
            self.execute("apply")
        self.assertEqual(self.mutations, ["deployment/shop-rest"] * 2)
        self.assertEqual(self.execute("status"), "reverted")

    def test_refuse_stale_plan(self):
        self.execute("plan")
        self.objects["namespace/test"]["metadata"]["uid"] = "new"
        with self.assertRaisesRegex(ValueError, "release changed"):
            self.execute("apply")
        self.assertFalse(self.mutations)

    def test_publication_preserves_placement(self):
        self.execute("plan")
        self.execute("apply")
        bindings = [evolve.layout(d)["placement"] for d in evolve.fetch(self.call, "test", "shop")[1]]
        old = workloads.render("test", "shop", "db")
        with self.assertRaisesRegex(ValueError, "replica counts"):
            topology.preserve_release(self.call, old, bindings)
        new = workloads.render("test", "shop", "db", rest_replicas=2, functions_replicas=2)
        result = topology.preserve_release(self.call, new, bindings)
        for obj in result["items"]:
            if obj["kind"] == "Deployment":
                self.assertEqual(evolve.layout(obj)["placement"], bindings[0])
                self.assertEqual(evolve.layout(obj)["lifecycle"], topology.DRAIN)
            else:
                self.assertNotIn("annotations", obj["metadata"])


if __name__ == "__main__":
    unittest.main()

import json
import unittest
from copy import deepcopy

import compute_nodes as worker
import topology
import workloads


def owner(kind, name):
    return [{"kind": kind, "controller": True, "apiVersion": "apps/v1", "name": name, "uid": "uid-" + name}]


class WorkerTest(unittest.TestCase):
    def setUp(self):
        self.args = (self.call, "lab", "shop", "worker-a", "10.0.0.4", "u1")
        self.ready = {"conditions": [{"type": "Ready", "status": "True"}]}
        self.obj = {"metadata": {"name": "worker-a", "uid": "u1", "resourceVersion": "7",
                                 "labels": {topology.HOST: "host-a", "kubernetes.io/os": "linux"}},
                    "status": dict(self.ready, addresses=[dict(type="InternalIP", address="10.0.0.4")]), "spec": {}}
        self.nodes = [self.obj]
        self.attached, self.pvs, self.pods, self.mutations, self.peers = [], [], [], [], []
        self.deps = {}
        for entry in workloads.render("lab", "shop", "db", rest_replicas=2)["items"]:
            if entry["kind"] == "Deployment":
                meta = entry["metadata"]
                meta.update(uid="uid-" + meta["name"], generation=1)
                n = entry["spec"]["replicas"]
                entry.update(status=dict(observedGeneration=1, readyReplicas=n, updatedReplicas=n,
                                         replicas=n, availableReplicas=n))
                self.deps["deployment/" + meta["name"]] = entry
        self.rs = {"metadata": {"uid": "uid-shop-rs", "namespace": "lab",
                                "ownerReferences": owner("Deployment", "shop-rest")}}

    def add_pod(self):
        pod = deepcopy(self.deps["deployment/shop-rest"]["spec"]["template"])
        pod["metadata"].update(uid="pod-1", resourceVersion="13", namespace="lab", name="shop-rest-88",
                               ownerReferences=owner("ReplicaSet", "shop-rs"))
        pod["spec"]["nodeName"] = "worker-a"
        pod["status"] = self.ready
        self.pods.append(pod)
        peer = deepcopy(pod)
        peer["spec"]["nodeName"] = "worker-b"
        self.peers.append(peer)
        return pod

    def call(self, verb, arg, *args, body=None):
        if verb == "exec":
            return b" sl local_address\n 0: 00000000:0BB8 00000000:0000 0A 0 0 0 0 0 0\n sl local_address\n" + getattr(self,"extra",b"")
        if verb == "get":
            if arg in self.deps:
                return json.dumps(self.deps[arg])
            if arg == "replicaset/shop-rs":
                return json.dumps(self.rs)
            if arg == "pods" and "-l" not in args:
                self.assertIn("--all-namespaces", args)
                self.assertIn("spec.nodeName=worker-a", args)
            items = {"nodes": self.nodes, "volumeattachments": self.attached, "persistentvolumes": self.pvs,
                     "pods": self.peers if "-l" in args else self.pods}[arg]
            return json.dumps({"items": items})
        data = json.loads(body)
        self.mutations.append(verb)
        expected = dict(uid="u1", resourceVersion="7")
        if verb == "patch":
            self.assertEqual(arg, "node/worker-a")
            self.assertEqual(data[:2], [{"op": "test", "path": "/metadata/" + key, "value": value}
                                        for key, value in expected.items()])
            self.obj["spec"]["unschedulable"] = data[-1]["value"]
            if data[-1]["value"]:
                self.obj["metadata"]["annotations"] = {worker.MARK: data[-2]["value"]}
            else:
                del self.obj["metadata"]["annotations"][worker.MARK]
            return
        self.assertEqual(arg, "--raw")
        self.assertEqual(args[1:], ("-f", "-"))
        if verb == "create":
            self.assertEqual(args[0], "/api/v1/namespaces/lab/pods/shop-rest-88/eviction")
            self.assertEqual(data["kind"], "Eviction")
            self.assertEqual(data["deleteOptions"], {"preconditions": dict(uid="pod-1", resourceVersion="13")})
            return
        self.assertEqual(verb, "delete")
        self.assertEqual(args[0], "/api/v1/nodes/worker-a")
        self.assertEqual(data, dict(apiVersion="v1", kind="DeleteOptions", preconditions=expected))
        self.nodes.clear()

    def test_active_socket_or_unknown_blocks_withdrawal(self):
        self.add_pod()
        self.extra=b"1: 00000000000000000000000000000000:0BB8 00000000000000000000000000000000:0000 01 0 0 0 0 0 0\n"
        self.assertFalse(worker.can_withdraw(*self.args))
        self.assertFalse(worker.drain(*self.args))
        self.extra=b"invalid\n"
        with self.assertRaises(ValueError):
            worker.can_withdraw(*self.args)
        self.assertFalse(self.mutations)

    def test_dedicated_worker_park_resume(self):
        self.assertTrue(worker.verify(self.call, *self.args[3:])["schedulable"])
        self.assertFalse(worker.drained(*self.args))
        self.assertTrue(worker.drain(*self.args))
        self.assertTrue(worker.drain(*self.args))
        self.assertTrue(worker.resume(*self.args)["schedulable"])
        self.assertTrue(worker.resume(*self.args)["schedulable"])
        self.assertEqual(self.mutations, ["patch", "patch"])

    def test_resume_rejects_extra_taints(self):
        self.assertTrue(worker.drain(*self.args))
        self.obj["spec"]["taints"] = [{"key": "maintenance", "effect": "NoSchedule"}]
        with self.assertRaises(ValueError):
            worker.resume(*self.args)
        self.assertEqual(self.mutations, ["patch"])

    def test_preserve_cordon_by_others(self):
        self.obj["spec"]["unschedulable"] = True
        with self.assertRaises(ValueError):
            worker.resume(*self.args)
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        self.assertFalse(self.mutations)

    def test_eviction_wait_for_deletion_and_replacement(self):
        pod = self.add_pod()
        self.assertFalse(worker.drain(*self.args))
        self.assertFalse(worker.drain(*self.args))
        pod["metadata"]["deletionTimestamp"] = "in-progress"
        self.assertFalse(worker.drain(*self.args))
        self.pods.clear()
        self.deps["deployment/shop-rest"]["status"]["availableReplicas"] = 1
        self.assertFalse(worker.drained(*self.args))
        self.deps["deployment/shop-rest"]["status"]["availableReplicas"] = 2
        self.assertTrue(worker.drained(*self.args))
        self.assertEqual(self.mutations, ["patch", "create"])

    def test_cloud_release_and_name_reuse(self):
        worker.drain(*self.args)
        with self.assertRaises(ValueError):
            worker.remove(*self.args)
        self.obj["metadata"]["uid"] = "replacement"
        with self.assertRaises(ValueError):
            worker.remove(*self.args, released=True)
        self.obj["metadata"]["uid"] = "u1"
        self.ready["conditions"][0]["status"] = "False"
        self.assertTrue(worker.remove(*self.args, released=True))
        self.assertTrue(worker.remove(*self.args, released=True))
        self.assertEqual(self.mutations, ["patch", "delete"])

    def test_data_and_control_protected(self):
        self.obj["metadata"]["labels"][topology.CONTROL[0]] = ""
        self.assertTrue(worker.discover(self.call)[0]["control"])
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        del self.obj["metadata"]["labels"][topology.CONTROL[0]]
        self.attached.append({"spec": {"nodeName": "worker-a"}})
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        self.attached.clear()
        self.pvs.append({"spec": {"local": {"path": "/existing"}}})
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        self.assertFalse(self.mutations)

    def test_foreign_or_last_pod_protected(self):
        pod = self.add_pod()
        pod["metadata"]["namespace"] = "other"
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        pod["metadata"]["namespace"] = "lab"
        pod["spec"]["volumes"].append({"persistentVolumeClaim": {"claimName": "data"}})
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        pod["spec"]["volumes"].pop()
        self.peers.clear()
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        self.assertFalse(self.mutations)

    def test_stale_or_non_private_worker(self):
        with self.assertRaises(ValueError):
            worker.verify(self.call, "worker-a", "10.0.0.4", "different")
        self.obj["status"]["addresses"][0]["address"] = "8.8.8.8"
        with self.assertRaises(ValueError):
            worker.verify(self.call, "worker-a", "8.8.8.8")
        self.assertFalse(self.mutations)

    def test_pinned_p2_node(self):
        self.deps["deployment/shop-rest"]["metadata"]["annotations"] = {
            topology.PLACEMENT: json.dumps({"plan": {"nodes": ["worker-a"]}})}
        with self.assertRaises(ValueError):
            worker.drain(*self.args)
        self.assertFalse(self.mutations)

    def test_mixed_rest_surge_only_marks_the_bound_outgoing_peer(self):
        import v3_apps
        dep = self.deps["deployment/shop-rest"]
        dep["metadata"].pop("labels", None)
        revision = "deployment.kubernetes.io/revision"
        dep["metadata"].update(resourceVersion="17", annotations={revision: "3"})
        dep["spec"].update(replicas=2)
        dep["spec"]["template"]["spec"]["topologySpreadConstraints"] = [
            dict(minDomains=2, matchLabelKeys=["pod-template-hash"], whenUnsatisfiable="DoNotSchedule")]
        self.rs["metadata"].update(name="shop-rs", annotations={revision: "3"})
        self.obj["status"]["allocatable"] = {"memory": "1141348Ki"}
        pod = self.add_pod()
        pod["status"]["phase"] = "Running"
        fn = deepcopy(pod)
        fn["metadata"]["labels"][topology.COMPONENT] = "functions"
        fn["spec"]["containers"][0].update(name="functions", image=workloads.FUNCTIONS_IMAGE)
        self.peers.extend([pod, fn])
        seats = [dict(name="anchor"), dict(name="worker-a", uid="u1")]
        record = dict(name="shop", namespace="lab", identity=dict(starterRole="mixed"))
        changes = []
        def call(verb, ref, *args, body=None):
            if verb == "patch":
                changes.append((ref, json.loads(body)))
                return
            if ref == "replicasets":
                return json.dumps({"items": [self.rs]})
            if ref == "pods" and "-l" not in args:
                self.assertIn("--field-selector=spec.nodeName=worker-a", args)
                return json.dumps({"items": [pod, dict(status=dict(phase="Running"),
                    spec=dict(nodeName="worker-a", containers=[dict(resources=dict(requests=dict(memory="912Mi")))]))]})
            return self.call(verb, ref, *args, body=body)
        def hint():
            v3_apps._rest_surge_hint(call, record, dep, seats)
        for target, key, value in [
                (self.obj["status"]["allocatable"], "memory", "1168Mi"),
                (dep["spec"], "replicas", 3),
                (record["identity"], "starterRole", "dedicated"),
                (self.rs["metadata"]["annotations"], revision, "2"),
                (self.rs["metadata"]["ownerReferences"][0], "uid", "foreign"),
                (self.obj["spec"], "taints", [{"key": topology.CONTROL[0], "effect": "NoSchedule"}])]:
            old = target.get(key)
            target[key] = value
            hint()
            self.assertFalse(changes)
            if old is None:
                del target[key]
            else:
                target[key] = old
        hint()
        (ref, ops), = changes
        self.assertEqual(ref, "pod/shop-rest-88")
        self.assertEqual([op["value"] for op in ops[:2]], ["pod-1", "13"])
        self.assertEqual(ops[-1]["value"], "-100")

    def test_scale_down_cost_preserves_operator_and_other_pods(self):
        pod = self.add_pod()
        self.rs["metadata"]["name"] = "shop-rs"
        foreign, manual = deepcopy(pod), deepcopy(pod)
        foreign["metadata"]["ownerReferences"][0]["uid"] = "foreign"
        manual["metadata"]["annotations"] = {worker.COST: "400"}
        self.peers.extend([foreign, manual, pod])

        def call(verb, ref, *args, body=None):
            if ref == "replicasets":
                return json.dumps({"items": [self.rs]})
            if verb == "patch":
                self.assertEqual(ref, "pod/shop-rest-88")
                ops = json.loads(body)
                self.assertEqual([op["value"] for op in ops[:2]], ["pod-1", "13"])
                self.assertEqual(ops[-1], {"op": "add", "value": "-100",
                                           "path": "/metadata/annotations/controller.kubernetes.io~1pod-deletion-cost"})
                pod["metadata"]["annotations"] = {worker.COST: "-100"}
                return
            return self.call(verb, ref, *args, body=body)

        self.assertEqual(worker.prefer_removal(call, "lab", "shop", {"worker-a": "wrong"}), 0)
        self.assertEqual(worker.prefer_removal(call, "lab", "shop", {"worker-a": "u1"}), 1)
        self.assertEqual(worker.prefer_removal(call, "lab", "shop", ["worker-a"]), 0)
        self.assertEqual(manual["metadata"]["annotations"][worker.COST], "400")



if __name__ == "__main__":
    unittest.main()

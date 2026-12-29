import json
import unittest
from copy import deepcopy

import metrics
import scaling
import topology
import workloads


class ScalingTest(unittest.TestCase):
    def setUp(self):
        self.manifest = scaling.render("lab", "shop", pool=4, budget=40, rest_max=4, rest_rps=120,
                                       functions_min=1, functions_max=3, functions_rps=35, stabilization=30)
        source = workloads.render("lab", "shop", "shop-secret", pool=4)
        self.objects = {"scaledobjects.keda.sh": {"items": []},
                        "horizontalpodautoscalers.autoscaling": {"items": []},
                        "nodes": {"items": []}}
        for item in source["items"]:
            if item["kind"] == "Deployment":
                meta = item["metadata"]
                meta.update(uid=meta["name"]+"-uid", generation=1)
                item["status"] = dict(observedGeneration=1, replicas=1, availableReplicas=1, updatedReplicas=1)
                self.objects["deployment/" + meta["name"]] = item

    def call(self, verb, target, output, fmt):
        self.assertEqual((verb, output, fmt), ("get", "-o", "json"))
        return json.dumps(self.objects[target]).encode()

    def registered(self):
        policies = self.objects["scaledobjects.keda.sh"]["items"]
        hpas = self.objects["horizontalpodautoscalers.autoscaling"]["items"]
        for policy in deepcopy(self.manifest["items"]):
            policies.append(policy)
            md, spec = policy["metadata"], policy["spec"]
            name = md["name"]
            md["uid"] = name + "-policy"
            policy["status"] = {"conditions": [{"type": "Ready", "status": "True"}]}
            owner = dict(kind="ScaledObject", name=name, uid=md["uid"],
                         apiVersion="keda.sh/v1alpha1", controller=True)
            hpas.append({"metadata": dict(name="keda-hpa-" + name, namespace="lab", ownerReferences=[owner]),
                         "spec": dict(scaleTargetRef=deepcopy(spec["scaleTargetRef"]),
                                      minReplicas=1, maxReplicas=spec["maxReplicaCount"])})
        return policies, hpas

    def test_policy_uses_per_replica_average_total_cluster_rate(self):
        scaling.preflight(self.call, self.manifest)
        for policy, role, rate, maximum in zip(self.manifest["items"], ["rest", "functions"],
                                                [120, 35], [4, 3]):
            self.assertEqual(policy["kind"], "ScaledObject")
            spec = policy["spec"]
            self.assertEqual(spec["scaleTargetRef"]["name"], "shop-" + role)
            self.assertEqual((spec["minReplicaCount"], spec["maxReplicaCount"]), (1, maximum))
            trigger, = spec["triggers"]
            self.assertEqual(trigger["metricType"], "AverageValue")
            self.assertEqual(trigger["metadata"], {
                "serverAddress": metrics.address("lab", "shop"), "query": metrics.query("shop", role),
                "threshold": str(rate), "ignoreNullValues": "false",
            })
            advanced = spec["advanced"]
            self.assertTrue(advanced["restoreToOriginalReplicaCount"])
            behavior = advanced["horizontalPodAutoscalerConfig"]["behavior"]
            self.assertEqual(behavior["scaleDown"]["stabilizationWindowSeconds"], 30)
            self.assertEqual(behavior["scaleUp"]["stabilizationWindowSeconds"], 0)
        self.assertNotIn("shop-secret", json.dumps(self.manifest))

    def test_constraints(self):
        for invalid in ({"rest_max": 7}, {"rest_max": 1, "rest_min": 2}, {"functions_min": 0},
                        {"functions_max": 101}, {"rest_rps": True}, {"functions_rps": 0},
                        {"stabilization": 14}, {"stabilization": 3601}):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                scaling.render("lab", "shop", 4, 60, **invalid)
        with self.assertRaisesRegex(ValueError, "40 available"):
            scaling.render("lab", "shop", 4, 39, rest_max=4)
        with self.assertRaises(ValueError):
            scaling.render("lab", "shop.other", 4, 40, rest_max=4)

    def test_pool_drift_and_incomplete_rollout(self):
        dep = self.objects["deployment/shop-rest"]
        dep["status"]["observedGeneration"] = 0
        with self.assertRaisesRegex(ValueError, "rollout"):
            scaling.preflight(self.call, self.manifest)
        dep["status"]["observedGeneration"] = 1
        env = dep["spec"]["template"]["spec"]["containers"][0]["env"]
        next(var for var in env if var["name"] == "PGRST_DB_POOL")["value"] = "5"
        with self.assertRaisesRegex(ValueError, "pool"):
            scaling.preflight(self.call, self.manifest)

    def test_p2_floor_and_budget(self):
        for name in ["a", "b"]:
            labels = {topology.HOST: name, "kubernetes.io/os": "linux", topology.CONTROL[0]: "true"}
            self.objects["nodes"]["items"].append({
                "metadata": dict(name=name, uid="node-"+name, labels=labels),
                "status": {"conditions": [{"type": "Ready", "status": "True"}]}})
        for budget in [20, 40]:
            plan = topology.plan(self.call, 2, 4, budget)
            for role in ["rest", "functions"]:
                dep = self.objects["deployment/shop-" + role]
                dep["metadata"]["annotations"] = {topology.PLACEMENT: json.dumps({"plan": plan})}
                dep["spec"]["replicas"] = 2
                dep["status"].update(replicas=2, updatedReplicas=2, availableReplicas=2)
            with self.assertRaisesRegex(ValueError, "budget" if budget == 20 else "floor"):
                scaling.preflight(self.call, self.manifest)
        for policy in self.manifest["items"]:
            policy["spec"]["minReplicaCount"] = 2
        scaling.preflight(self.call, self.manifest)
        del self.objects["deployment/shop-rest"]["metadata"]["annotations"]
        with self.assertRaisesRegex(ValueError, "partial"):
            scaling.preflight(self.call, self.manifest)

    def test_exclusive_ownership_and_reconciliation(self):
        policies, hpas = self.registered()
        scaling.preflight(self.call, self.manifest)
        self.assertEqual(scaling.controllers(self.call, "lab", "shop", ready=True),
                         ["shop-rest", "shop-functions"])
        hpas[0]["metadata"]["ownerReferences"][0]["uid"] = "other-uid"
        with self.assertRaisesRegex(ValueError, "ownership"):
            scaling.preflight(self.call, self.manifest)
        hpas.clear()
        with self.assertRaisesRegex(ValueError, "waiting"):
            scaling.controllers(self.call, "lab", "shop", ready=True)
        policies[0]["metadata"]["annotations"] = {}
        with self.assertRaisesRegex(ValueError, "foreign ScaledObject"):
            scaling.controllers(self.call, "lab", "shop")

    def test_foreign_hpa_or_policy_cannot_compete(self):
        policies, hpas = self.registered()
        for objects in (policies, hpas):
            extra = deepcopy(objects[0])
            objects.append(extra)
            extra["metadata"]["name"] = "external-manager"
            with self.assertRaisesRegex(ValueError, "competing"):
                scaling.preflight(self.call, self.manifest)
            extra["spec"]["scaleTargetRef"]["name"] = "other-app"
            scaling.preflight(self.call, self.manifest)
            extra["metadata"]["name"] = objects[0]["metadata"]["name"]
            with self.assertRaisesRegex(ValueError, "competing"):
                scaling.preflight(self.call, self.manifest)
            objects.pop()

    def test_operator_not_ready_and_unreconciled_hpa(self):
        policies, hpas = self.registered()
        policies[0]["status"]["conditions"][0]["status"] = "False"
        with self.assertRaisesRegex(ValueError, "not Ready"):
            scaling.controllers(self.call, "lab", "shop", ready=True)
        policies[0]["status"]["conditions"][0]["status"] = "True"
        hpas[0]["spec"]["maxReplicas"] = 5
        with self.assertRaisesRegex(ValueError, "limits"):
            scaling.controllers(self.call, "lab", "shop", ready=True)


if __name__ == "__main__":
    unittest.main()

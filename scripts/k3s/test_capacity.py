import copy
from datetime import datetime, timedelta, timezone
import json
import unittest

import capacity
import compute
import metrics
import scaling
import topology
import workloads


class CapacityTest(unittest.TestCase):
    def setUp(self):
        self.objects = {}
        self.seats = []
        self.cpu = []
        self.rps = {"rest": 0, "functions": 0}
        self.pods = []
        self.sets = []
        self.hpas = []
        self.objects.update({"pods": {"items": self.pods}, "replicasets": {"items": self.sets},
                             "horizontalpodautoscalers.autoscaling": {"items": self.hpas}})
        for item in workloads.render("lab", "shop", "creds")["items"]:
            meta = item["metadata"]
            ref = item["kind"].lower() + "/" + meta["name"]
            meta["uid"] = ref
            if item["kind"] == "Service":
                item["spec"]["selector"] = metrics.selector("shop")
                item["spec"]["ports"][0]["targetPort"] = item["spec"]["ports"][0]["port"]
            elif item["kind"] == "Deployment":
                meta.update(generation=1, annotations={topology.AUTOSCALE: "service/" + meta["name"]})
                item["status"] = dict(replicas=1, updatedReplicas=1, readyReplicas=1, availableReplicas=1,
                                      observedGeneration=1)
            # The renderer reuses Python metadata dictionaries. Freeze each resource.
            self.objects[ref] = json.loads(json.dumps(item))
        policy = scaling.render("lab", "shop", 8, 120)
        self.objects["scaledobjects.keda.sh"] = policy
        for so in policy["items"]:
            name = so["metadata"]["name"]
            so["metadata"]["uid"] = "so-" + name
            so["status"] = {"conditions": [{"type": "Ready", "status": "True"}]}
            self.hpas.append({
                "metadata": dict(name="keda-hpa-" + name, namespace="lab", ownerReferences=[
                    dict(kind="ScaledObject", name=name, controller=True, apiVersion="keda.sh/v1alpha1",
                         uid="so-" + name)]),
                "spec": dict(scaleTargetRef=so["spec"]["scaleTargetRef"], minReplicas=1, maxReplicas=6,
                             metrics=[dict(type="External", external=dict(metric=dict(name="s0-prometheus"),
                                                                         target=dict(type="AverageValue")))]),
                "status": dict(desiredReplicas=1, conditions=[
                    dict(type=t, status="True") for t in ("ScalingActive", "AbleToScale")],
                    currentMetrics=[dict(type="External", external=dict(metric=dict(name="s0-prometheus"),
                                                                         current=dict(averageValue="0")))])})
            self.sets.append(dict(metadata=dict(uid="rs-" + name, ownerReferences=[
                dict(controller=True, kind="Deployment", uid="deployment/" + name, apiVersion="apps/v1")])))
            self.pods.append(dict(metadata=dict(labels=so["metadata"]["labels"], ownerReferences=[
                dict(controller=True, kind="ReplicaSet", uid="rs-" + name, apiVersion="apps/v1")]),
                spec=dict(nodeName="a"), status=dict(phase="Running", conditions=[dict(type="Ready", status="True")])))

    def call(self, verb, ref, *args):
        self.assertEqual(verb, "get")
        if ref == "--raw":
            if args[0] == "/apis/metrics.k8s.io/v1beta1/nodes":
                return json.dumps(self.node_metrics)
            if "metrics.k8s.io" in args[0]:
                return json.dumps(dict(items=self.cpu))
            role = "rest" if "rest" in args[0] else "functions"
            return json.dumps({"data": {"result": [{"value": [1234, self.rps[role]]}]}})
        return json.dumps(self.objects[ref])

    def read(self):
        return capacity.observe(self.call, "lab", "shop")

    def pending(self, reason):
        dep = self.objects["deployment/shop-rest"]
        dep["spec"]["replicas"] = 2
        dep["status"].update(updatedReplicas=2, replicas=2)
        self.hpas[0]["status"]["desiredReplicas"] = 2
        self.hpas[0]["status"]["currentMetrics"][0]["external"]["current"]["averageValue"] = "130500m"
        self.rps["rest"] = 261
        self.pods.append(dict(metadata=self.pods[0]["metadata"], spec={},
                              status=dict(phase="Pending", conditions=[dict(type="PodScheduled", status="False",
                                                                            reason="Unschedulable", message=reason)])))

    def test_terminating_pods_hold_even_when_deployment_is_ready(self):
        for _ in range(3):
            pod = copy.deepcopy(self.pods[0])
            pod["metadata"]["deletionTimestamp"] = "2026-12-16T13:27:09Z"
            self.pods.append(pod)
        obs = self.read()
        self.assertEqual((obs["signal"], obs["reason"], obs["terminating"]),
                         ("hold", "waiting for pod termination", 3))
        del self.pods[-3:]
        self.assertEqual(self.read()["signal"], "down")

    def test_hot_but_fully_scheduled_does_not_purchase(self):
        self.rps["rest"] = 2100
        self.hpas[0]["status"]["currentMetrics"][0]["external"]["current"]["averageValue"] = "2100"
        self.assertEqual(self.read()["signal"], "hold")

    def node(self, name="a", cpu="3000m", memory="2Gi", cores="4", size="16Gi"):
        if "nodes" not in self.objects:
            self.objects["nodes"] = {"items": []}
            self.node_metrics = {"items": []}
        meta = dict(name=name, uid="uid-" + name,
                    labels={"kubernetes.io/os": "linux", topology.HOST: name})
        ip = "10.0.0." + str(len(self.seats)+1)
        self.seats.append(dict(name=name, ip=ip, uid=meta["uid"]))
        self.objects["nodes"]["items"].append(dict(metadata=meta, spec={}, status=dict(
            addresses=[dict(type="InternalIP", address=ip)],
            allocatable=dict(cpu=cores, memory=size), conditions=[dict(type="Ready", status="True")])))
        row = dict(metadata=meta, timestamp=datetime.now(timezone.utc).isoformat(),
                   usage=dict(cpu=cpu, memory=memory))
        self.node_metrics["items"].append(row)
        return row

    def full(self):
        dep = self.objects["deployment/shop-rest"]
        dep["spec"]["replicas"] = 6
        dep["status"].update(replicas=6, readyReplicas=6, availableReplicas=6, updatedReplicas=6)
        self.hpas[0]["status"]["desiredReplicas"] = 6
        self.hpas[0]["status"]["currentMetrics"][0]["external"]["current"]["averageValue"] = "350000m"
        self.rps["rest"] = 2100
        self.pods.extend(copy.deepcopy(self.pods[0]) for _ in range(5))

        for i, pod in enumerate(self.pods):
            if pod["metadata"]["labels"][topology.COMPONENT] != "rest":
                continue
            meta = dict(name="rest-"+str(i), uid="pod-"+str(i), namespace="lab")
            pod["metadata"].update(meta, creationTimestamp="2020-01-01T00:00:00Z")
            pod["spec"]["containers"] = [dict(name="rest", resources=dict(requests=dict(cpu="100m")))]
            self.cpu.append(dict(metadata=meta, timestamp=datetime.now(timezone.utc).isoformat(),
                                 containers=[dict(name="rest", usage=dict(cpu="90m"))]))

    def proactive(self):
        return capacity.observe(self.call, "lab", "shop", proactive=True, seats=self.seats)

    def test_only_registered_hosts_and_fresh_application_cpu_count(self):
        node = self.node(cpu="40m", memory="13Gi")
        self.full()
        self.assertEqual(self.proactive()["signal"], "up")
        self.assertEqual(capacity.observe(self.call, "lab", "shop", proactive=True)["signal"], "hold")
        for row in self.cpu:
            row["containers"][0]["usage"]["cpu"] = "70m"
        self.assertEqual(self.proactive()["signal"], "hold")
        for row in self.cpu:
            row["containers"][0]["usage"]["cpu"] = "90m"
        good = self.cpu.pop()
        self.assertEqual(self.proactive()["signal"], "hold")
        for bad in (dict(good, timestamp="2020-01-02T00:00:00Z"),
                    dict(good, metadata=dict(good["metadata"], uid="other"))):
            self.cpu.append(bad)
            self.assertEqual(self.proactive()["signal"], "hold")
            self.cpu.pop()
        self.cpu.append(good)
        self.node("foreign", cpu="32", cores="32")
        self.seats.pop()
        node["usage"]["memory"] = "1Gi"
        self.assertEqual(self.proactive()["signal"], "hold")
        node["usage"]["cpu"] = "3"
        self.pods[0]["spec"]["nodeName"] = "foreign"
        self.assertEqual(self.proactive()["signal"], "hold")
        self.pods[0]["spec"]["nodeName"] = "a"
        self.seats[0]["uid"] = "replacement"
        self.assertEqual(self.proactive()["signal"], "hold")

    def test_proactive_requires_distinct_node_and_pod_windows(self):
        node = self.node()
        self.full()
        cfg = dict(cluster="lab", minNodes=1, maxNodes=2, proactive=True, anchor=self.seats[0], workers=[])
        pool = compute.Pool(self.call, None, cfg, "lab", "shop")
        history = {}
        now = datetime.now(timezone.utc)
        for i, (host, app, expected) in enumerate([(45,45,"hold"),(45,30,"hold"),(30,30,"hold"),
                                                   (15,30,"hold"),(15,15,"up")]):
            node["timestamp"] = (now-timedelta(seconds=host)).isoformat()
            for row in self.cpu:
                row["timestamp"] = (now-timedelta(seconds=app)).isoformat()
            action, history = compute.decision(pool.demand(), history, 100+10*i, cfg)
            self.assertEqual(action, expected)
        self.assertEqual(history["windows"], 3)


    def test_proactive_windows_cannot_mix_services_or_pending(self):
        history = {}
        cfg = dict(upWindows=1, proactive=True)
        for i, role in enumerate(("rest", "functions", "rest", "rest")):
            obs = dict(signal="up", sampledAt=i, sampleEnd=i, component=role)
            action, history = compute.decision(obs, history, 10*i, cfg)
            self.assertEqual(action, "up" if i==3 else "hold")
        _, history = compute.decision(dict(signal="up"), history, 50, cfg)
        action, history = compute.decision(obs, history, 60, cfg)
        self.assertEqual((action,history["windows"]), ("hold",1))

    def test_proactive_ignores_parked_worker_but_rejects_an_ip_change(self):
        self.node()
        self.node("parked",cpu="0")
        self.objects["nodes"]["items"][1]["spec"]["unschedulable"] = True
        self.full()
        self.assertEqual(self.proactive()["signal"], "up")
        self.seats[0]["ip"] = "10.0.0.9"
        self.assertEqual(self.proactive()["signal"], "hold")

    def test_fully_scheduled_proactive_only_with_pressure_and_load(self):
        row = self.node(cpu="3000000000n")
        self.rps["rest"] = 2100
        self.assertEqual(self.proactive()["signal"], "hold")
        self.full()
        self.assertEqual(self.read()["signal"], "hold")
        obs = self.proactive()
        self.assertEqual((obs["signal"], obs["cpuPercent"], obs["memoryPercent"]), ("up", 75, 12.5))
        row["usage"]["cpu"] = "2999999u"
        self.assertEqual(self.proactive()["signal"], "hold")
        row["usage"]["memory"] = "13Gi"
        self.assertEqual(self.proactive()["signal"], "up")
        self.rps["rest"] = 600
        self.assertEqual(self.proactive()["signal"], "hold")
        self.rps["rest"] = 2100
        self.hpas[0]["status"]["currentMetrics"][0]["external"]["current"]["averageValue"] = "100"
        self.assertEqual(self.proactive()["signal"], "hold")

    def test_weighted_capacity_and_scale_in_guard(self):
        self.node(cpu="0", cores="8")
        row = self.node("b", cpu="2", cores="2", size="10Gi", memory="8388608Ki")
        obs = self.proactive()
        self.assertEqual((obs["signal"], obs["cpuPercent"]), ("hold", 20))
        row["usage"].update(cpu="100m", memory="6Gi")
        self.assertEqual(self.proactive()["signal"], "hold")
        row["usage"]["memory"] = "5Gi"
        self.assertEqual(self.proactive()["signal"], "down")
        self.full()
        row["usage"]["cpu"] = "2"
        self.assertEqual(self.proactive()["signal"], "hold")

    def test_bad_pressure_samples_do_not_buy_or_release(self):
        row = self.node()
        now = datetime.now(timezone.utc)
        for seconds in (-100, 60):
            row["timestamp"] = (now + timedelta(seconds=seconds)).isoformat()
            self.assertEqual(self.proactive()["reason"], "missing or stale node metrics")
        self.full()
        row["timestamp"] = now.isoformat()
        for invalid in ("", "NaN", "1Gi", "-1", None):
            row["usage"]["cpu"] = invalid
            self.assertEqual(self.proactive()["signal"], "hold")
        row["usage"]["cpu"] = "4"
        self.node_metrics["items"].append(row)
        self.assertEqual(self.proactive()["signal"], "hold")
        self.node_metrics["items"].clear()
        self.assertEqual(self.proactive()["signal"], "hold")

    def test_pending_shortage_can_still_use_existing_path(self):
        self.pending("Insufficient cpu")
        self.assertEqual(self.proactive()["signal"], "up")

    def test_pending_capacity(self):
        self.pending("0/3 nodes are available: 1 Insufficient cpu, 2 node(s) were unschedulable.")
        self.assertEqual(self.read(), dict(signal="up", reason="insufficient scheduling capacity",
                                            desired=3, ready=2, pending=1))
        self.rps["rest"] = 5
        self.assertEqual(self.read()["signal"], "hold")

    def test_only_live_capacity_failures_count(self):
        self.pending("1 Insufficient memory")
        for message in ("1 Insufficient memory", "3 Too many pods"):
            self.pods[-1]["status"]["conditions"][0]["message"] = message
            self.assertEqual(self.read()["signal"], "up")
        for message in ("2 Insufficient cpu, 1 untolerated taint", "2 nodes were unschedulable", "1 node(s) did not match affinity",
                        "preemption: 1 Insufficient cpu"):
            self.pods[-1]["status"]["conditions"][0]["message"] = message
            self.assertEqual(self.read()["signal"], "hold")
        self.pods[-1]["status"]["conditions"][0]["message"] = "1 Insufficient cpu"
        self.sets[0]["metadata"]["ownerReferences"][0]["uid"] = "foreign"
        self.assertEqual(self.read()["signal"], "hold")

    def test_down_requires_both_idle_and_healthy(self):
        self.assertEqual(self.read()["signal"], "down")
        self.rps["functions"] = 36
        self.assertEqual(self.read()["signal"], "hold")
        self.rps["functions"] = 0
        self.hpas[1]["status"]["currentMetrics"][0]["external"]["current"]["averageValue"] = "35001m"
        self.assertEqual(self.read()["signal"], "hold")
        self.hpas[1]["status"]["currentMetrics"][0]["external"]["current"]["averageValue"] = "35"
        self.assertEqual(self.read()["signal"], "down")
        self.pods[1]["metadata"]["deletionTimestamp"] = "now"
        self.assertEqual(self.read()["signal"], "hold")

    def test_bad_metrics_or_partial_p3_cannot_signal(self):
        self.rps["functions"] = "NaN"
        self.assertEqual(self.read()["signal"], "hold")
        self.rps["functions"] = 0
        self.hpas[0]["status"]["conditions"][0]["status"] = "False"
        self.assertEqual(self.read()["signal"], "hold")
        self.hpas[0]["status"]["conditions"][0]["status"] = "True"
        self.hpas[1]["status"]["currentMetrics"] = []
        self.assertEqual(self.read()["signal"], "hold")

    def test_fixed_placement_not_purchased_around(self):
        self.pending("1 Insufficient cpu")
        dep = self.objects["deployment/shop-rest"]
        dep["metadata"]["annotations"][topology.PLACEMENT] = "{}"
        self.assertEqual(self.read()["signal"], "hold")
        del dep["metadata"]["annotations"][topology.PLACEMENT]
        dep["spec"]["template"]["spec"]["nodeSelector"] = {"pool": "pinned"}
        self.assertEqual(self.read()["signal"], "hold")

    def test_debounce_and_cooldown(self):
        previous = None
        for now, signal, expected in [(0, "up", "hold"), (1, "up", "hold"), (6, "up", "hold"),
                                      (12, "hold", "hold"), (18, "up", "hold"), (24, "up", "hold"),
                                      (30, "up", "up"), (320, "down", "hold"), (330, "down", "hold"),
                                      (430, "down", "hold"), (440, "down", "down")]:
            action, state = capacity.decide({"signal": signal}, previous, now, down_windows=2)
            self.assertEqual(action, expected, (now, state))
            previous = state if action == "hold" else {"lastChange": now}

    def test_bad_window(self):
        for opts in (dict(up_windows=0), dict(down_windows=-2), dict(cooldown=-1), dict(max_gap=3)):
            with self.assertRaises(ValueError):
                capacity.decide(dict(signal="up"), None, 0, **opts)


if __name__ == "__main__":
    unittest.main()

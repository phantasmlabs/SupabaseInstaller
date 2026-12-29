"""Render KEDA-owned business RPS policies and verify exclusive scale ownership."""

import json
import re

import metrics
import topology
import workloads

_COMPONENTS = ("rest", "functions")
_MANAGED = "supabase-manager.io/scaling-policy"
_POOL = "supabase-manager.io/connection-pool"
_BUDGET = "supabase-manager.io/connection-budget"


def _require(ok, message):
    if not ok:
        raise ValueError(message)


def _identity(namespace, name):
    _require(all(isinstance(s, str) and re.fullmatch(workloads.LABEL, s) for s in (namespace, name))
             and name[0].isalpha() and len(name) <= 43, "invalid K3s application identity")


def _labels(name, component):
    return {topology.INSTANCE: name, topology.COMPONENT: component, topology.MANAGER: "supabase-manager"}


def render(namespace, name, pool, budget, rest_min=1, rest_max=6, rest_rps=100,
           functions_min=1, functions_max=6, functions_rps=100, stabilization=120):
    """RPS is the sum across the service. HPA divides by a per-replica target."""
    _identity(namespace, name)
    topology._required(rest_max, pool, budget)
    _require(type(stabilization) is int and 15 <= stabilization <= 3600,
             "downscale stabilization must be 15..3600 seconds")
    objects = []
    for role, low, high, rate in (("rest", rest_min, rest_max, rest_rps),
                                  ("functions", functions_min, functions_max, functions_rps)):
        _require(type(low) is int and type(high) is int and 1 <= low <= high <= 100,
                 role + " replicas must satisfy 1 <= min <= max <= 100")
        _require(type(rate) is int and 1 <= rate <= 1000000, role + " RPS must be 1..1000000")
        target = name + "-" + role
        # No scale-to-zero. HPA controls in-range stabilization. A missing series
        # must fail the metric rather than masquerading as an idle application.
        behavior = {
            "scaleUp": {"stabilizationWindowSeconds": 0, "selectPolicy": "Max",
                        "policies": [{"type": "Percent", "value": 100, "periodSeconds": 15},
                                     {"type": "Pods", "value": 2, "periodSeconds": 15}]},
            "scaleDown": {"stabilizationWindowSeconds": stabilization,
                          "policies": [{"type": "Percent", "value": 50, "periodSeconds": 30}]},
        }
        objects.append({
            "apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
            "metadata": {"namespace": namespace, "name": target, "labels": _labels(name, role),
                         "annotations": {_MANAGED: "prometheus-v1", _POOL: str(pool), _BUDGET: str(budget)}},
            "spec": {
                "scaleTargetRef": {"apiVersion": "apps/v1", "kind": "Deployment", "name": target},
                "pollingInterval": 5, "minReplicaCount": low, "maxReplicaCount": high,
                "advanced": {"restoreToOriginalReplicaCount": True, "horizontalPodAutoscalerConfig": {
                    "name": "keda-hpa-" + target, "behavior": behavior}},
                "triggers": [{"type": "prometheus", "metricType": "AverageValue", "metadata": {
                    "serverAddress": metrics.address(namespace, name), "query": metrics.query(name, role),
                    "threshold": str(rate), "ignoreNullValues": "false"}}],
            },
        })
    return {"apiVersion": "v1", "kind": "List", "items": objects}


def controllers(call, namespace, name, ready=False):
    """Return only our named policies; never adopt orphaned or conflicting HPAs."""
    _identity(namespace, name)
    targets = {name + "-" + role: role for role in _COMPONENTS}
    owned = {}
    observed = set()
    for kind in ("scaledobjects.keda.sh", "horizontalpodautoscalers.autoscaling"):
        for obj in topology._items(call, kind):
            meta = obj["metadata"]
            ref = obj["spec"]["scaleTargetRef"]
            target = ref["name"]
            policy = kind == "scaledobjects.keda.sh"
            expected = target if policy else "keda-hpa-" + target
            reserved = meta["name"] in (targets if policy else {"keda-hpa-" + t for t in targets})
            is_deploy = ref.get("kind", "Deployment").lower() == "deployment"
            if not reserved and (target not in targets or not is_deploy):
                continue
            _require(target in targets and is_deploy and ref.get("apiVersion", "apps/v1") == "apps/v1"
                     and meta["name"] == expected and meta["namespace"] == namespace
                     and not meta.get("deletionTimestamp"), "competing or terminating controller: " + meta["name"])
            if policy:
                _require(target not in owned and meta.get("uid")
                         and _labels(name, targets[target]).items() <= meta.get("labels", {}).items()
                         and meta.get("annotations", {}).get(_MANAGED) == "prometheus-v1",
                         "foreign ScaledObject: " + target)
                if ready:
                    _require(any(c["type"] == "Ready" and c["status"] == "True"
                                 for c in obj.get("status", {}).get("conditions", [])),
                             "ScaledObject not Ready: " + target)
                owned[target] = obj
            else:
                owners = [r for r in meta.get("ownerReferences", []) if r.get("controller") is True]
                _require(target in owned and target not in observed and len(owners) == 1
                         and owners[0].get("kind") == "ScaledObject" and owners[0].get("name") == target
                         and owners[0].get("apiVersion") == "keda.sh/v1alpha1"
                         and owners[0].get("uid") == owned[target]["metadata"]["uid"],
                         "HPA ownership mismatch: " + target)
                if ready:
                    spec = owned[target]["spec"]
                    _require(obj["spec"].get("minReplicas", 1) == spec["minReplicaCount"]
                             and obj["spec"]["maxReplicas"] == spec["maxReplicaCount"],
                             "HPA limits not reconciled: " + target)
                observed.add(target)
    if ready:
        _require(observed == set(targets), "waiting for KEDA-owned HPAs")
    return [t for t in targets if t in owned]


def preflight(call, manifest):
    """Check live P1/P2 deployment identities, pool, HA floor and existing controllers."""
    policies = manifest["items"]
    _require(len(policies) == 2, "expected REST and Functions policies")
    meta = policies[0]["metadata"]
    namespace, name = meta["namespace"], meta["labels"][topology.INSTANCE]
    managed = controllers(call, namespace, name)
    pool = int(meta["annotations"][_POOL])
    budget = int(meta["annotations"][_BUDGET])
    required = topology._required(policies[0]["spec"]["maxReplicaCount"], pool, budget)
    bindings = []
    for role, so in zip(_COMPONENTS, policies):
        dep_name = name + "-" + role
        scaling = so["spec"]
        _require(so["metadata"]["namespace"] == namespace and so["metadata"]["name"] == dep_name
                 and scaling["scaleTargetRef"]["name"] == dep_name, "incorrect policy target")
        dep = json.loads(call("get", "deployment/" + dep_name, "-o", "json"))
        md, spec = dep["metadata"], dep["spec"]
        labels = _labels(name, role)
        _require(md["name"] == dep_name and md["namespace"] == namespace and md["uid"]
                 and not md.get("deletionTimestamp") and not spec.get("paused")
                 and labels.items() <= md["labels"].items()
                 and spec["selector"] == {"matchLabels": labels}, "not an active P1/P2 deployment")
        containers = spec["template"]["spec"]["containers"]
        _require(len(containers) == 1 and containers[0]["name"] == role and
                 containers[0]["image"] == (workloads.REST_IMAGE if role == "rest" else workloads.FUNCTIONS_IMAGE),
                 "unexpected application containers")
        if role == "rest":
            values = [v.get("value") for v in containers[0]["env"] if v["name"] == "PGRST_DB_POOL"]
            _require(values == [str(pool)], "live REST connection pool differs from policy")
        _require(1 <= spec["replicas"] <= scaling["maxReplicaCount"], "current replicas exceed policy limits")
        if dep_name not in managed:
            status = dep["status"]
            _require(status.get("observedGeneration") == md["generation"] and
                     all(status.get(k) == spec["replicas"] for k in ("updatedReplicas", "replicas", "availableReplicas")),
                     "wait for deployment rollout before enabling autoscaling")
        bindings.append(md.get("annotations", {}).get(topology.PLACEMENT))
    _require(bindings[0] == bindings[1], "partial P2 placement; resume evolution first")
    if bindings[0]:
        plan = json.loads(bindings[0])["plan"]
        topology.recheck(call, plan)
        _require(plan["pool"] == pool and plan["budget"] >= required, "P2 connection budget exceeded")
        _require(all(s["spec"]["minReplicaCount"] >= plan["target"] for s in policies),
                 "minimum replicas would violate P2 placement floor")

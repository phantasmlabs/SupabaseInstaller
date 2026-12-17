"""Read-only P3 workload observations and debounce for P4 compute capacity."""
from datetime import datetime, timezone
import json
import math
import re

import autoscale
import compute_nodes
import metrics
import scaling
import topology


def _owner(obj, kind):
    owners = [r for r in obj["metadata"].get("ownerReferences", []) if r.get("controller") is True]
    if len(owners) == 1 and owners[0]["kind"] == kind and owners[0]["apiVersion"] == "apps/v1":
        return owners[0]["uid"]
    return None


def _shortage(pod):
    """Ignore preemption diagnostics, which may refer to a different cause."""
    if pod["status"]["phase"] != "Pending" or pod["spec"].get("nodeName"):
        return False
    for condition in pod["status"].get("conditions", []):
        if (condition["type"] == "PodScheduled" and condition["status"] == "False"
                and condition.get("reason") == "Unschedulable"):
            message = condition.get("message", "").split("preemption:", 1)[0]
            return bool(re.search(r"\b(Insufficient (cpu|memory)|Too many pods)\b", message))
    return False


def _rate(hpa):
    """Kubernetes external metrics are expressed as decimal quantities."""
    conditions = {c["type"]: c["status"] for c in hpa["status"].get("conditions", [])}
    if any(conditions.get(k) != "True" for k in ("AbleToScale", "ScalingActive")):
        return None
    samples = hpa["status"].get("currentMetrics", [])
    if len(samples) != 1 or samples[0].get("type") != "External":
        return None
    sample = samples[0]["external"]
    configured, = hpa["spec"]["metrics"]
    if (configured["type"] != "External" or configured["external"]["target"]["type"] != "AverageValue"
            or sample["metric"]["name"] != configured["external"]["metric"]["name"]):
        return None
    raw = sample["current"].get("averageValue", "")
    match = re.fullmatch(r"(\d+(?:\.\d+)?)([numkM]?)", raw)
    if match:
        return float(match[1]) * {"n": 1e-9, "u": 1e-6, "m": 1e-3, "": 1, "k": 1e3, "M": 1e6}[match[2]]
    return None


def _quantity(text, resource):
    """Convert node capacity and metrics-server usage to cores or bytes."""
    units = {"": 1, "n": 1e-9, "u": 1e-6, "m": 1e-3}
    if resource == "memory":
        units.update(Ki=1024, Mi=1024**2, Gi=1024**3, Ti=1024**4,
                     k=1000, M=1000**2, G=1000**3, T=1000**4)
    match = re.fullmatch(r"(\d+(?:\.\d+)?)([A-Za-z]*)", text)
    if not match or match[2] not in units:
        raise ValueError("invalid node quantity")
    value = float(match[1]) * units[match[2]]
    if not math.isfinite(value):
        raise ValueError("invalid node quantity")
    return value


def _pressure(call):
    """Aggregate only schedulable workers. A missing sample cannot mean idle."""
    nodes = {n["name"]: obj for n, obj in compute_nodes._inventory(call) if n["schedulable"]}
    page = json.loads(call("get", "--raw", "/apis/metrics.k8s.io/v1beta1/nodes"))
    if not nodes or page.get("metadata", {}).get("continue"):
        raise ValueError("missing nodes or truncated metrics")
    samples = {row["metadata"]["name"]: row for row in page["items"]}
    if len(samples) != len(page["items"]) or not nodes.keys() <= samples.keys():
        raise ValueError("incomplete or duplicate metrics")
    now = datetime.now(timezone.utc)
    usage, capacity = dict(cpu=0, memory=0), dict(cpu=0, memory=0)
    low = True
    for name, obj in nodes.items():
        sample = samples[name]
        stamp = datetime.fromisoformat(sample["timestamp"].replace("Z", "+00:00"))
        if not -5 <= (now - stamp).total_seconds() <= 60:
            raise ValueError("stale node metric")
        for resource, limit in (("cpu", 35), ("memory", 60)):
            available = _quantity(obj["status"]["allocatable"][resource], resource)
            used = _quantity(sample["usage"][resource], resource)
            if available <= 0:
                raise ValueError("empty node capacity")
            usage[resource] += used
            capacity[resource] += available
            low = low and 100 * used < limit * available
    return 100 * usage["cpu"] / capacity["cpu"], 100 * usage["memory"] / capacity["memory"], low


def observe(call, namespace, name, proactive=False):
    """Check both managed services before returning a single pool signal."""
    result = dict(signal="hold", reason="unavailable", pending=0, desired=0, ready=0)
    control = {}

    def capture(verb, kind, *args):
        raw = call(verb, kind, *args)
        control[kind] = {x["metadata"]["name"]: x for x in json.loads(raw)["items"]}
        return raw

    try:
        # Inspect the exact policies and HPA objects validated by the P3 owner check.
        scaling.controllers(capture, namespace, name, ready=True)
        rates = autoscale.signals(call, namespace, name)
        selector = f"{topology.INSTANCE}={name},{topology.MANAGER}=supabase-manager"
        sets = topology._items(call, "replicasets", "-l", selector)
        pods = topology._items(call, "pods", "-l", selector)
        idle, saturated, at_limit = True, False, False
        for role in metrics.PORTS:
            target = name + "-" + role
            dep, _, locked, routed = autoscale.binding(call, name, role)
            meta, spec, status = dep["metadata"], dep["spec"], dep["status"]
            template = spec["template"]["spec"]
            if (topology.PLACEMENT in meta.get("annotations", {}) or template.get("affinity")
                    or template.get("nodeSelector") or template.get("nodeName")):
                return dict(result, reason="fixed placement")
            desired, ready = spec["replicas"], status.get("readyReplicas", 0)
            result["desired"] += desired
            result["ready"] += ready
            policy = control["scaledobjects.keda.sh"][target]
            hpa = control["horizontalpodautoscalers.autoscaling"]["keda-hpa-" + target]
            minimum = policy["spec"]["minReplicaCount"]
            if (not locked or not routed or spec.get("paused") or desired < minimum
                    or desired > policy["spec"]["maxReplicaCount"]
                    or status.get("observedGeneration") != meta["generation"]
                    or desired != status.get("updatedReplicas") or desired != status.get("replicas")
                    or desired != hpa["status"].get("desiredReplicas")
                    or ready != status.get("availableReplicas", 0)):
                return dict(result, reason="rollout or controller transition")
            trigger, = policy["spec"]["triggers"]
            threshold = float(trigger["metadata"]["threshold"])
            rate = _rate(hpa)
            if (not math.isfinite(threshold) or threshold <= 0 or rate is None or not math.isfinite(rate)
                    or trigger["type"] != "prometheus" or trigger["metadata"]["query"] != metrics.query(name, role)
                    or trigger["metadata"]["serverAddress"] != metrics.address(namespace, name)
                    or trigger["metadata"]["ignoreNullValues"] != "false"):
                return dict(result, reason="invalid metric")
            owned = {rs["metadata"]["uid"] for rs in sets if _owner(rs, "Deployment") == meta["uid"]
                     and not rs["metadata"].get("deletionTimestamp")}
            members = [pod for pod in pods if pod["metadata"]["labels"].get(topology.COMPONENT) == role]
            terminating = sum(bool(p["metadata"].get("deletionTimestamp")) for p in members)
            if terminating:
                return dict(result, reason="waiting for pod termination", component=role, terminating=terminating)
            if len(members) != desired or any(_owner(p, "ReplicaSet") not in owned for p in members):
                return dict(result, reason="unstable pod ownership")
            pending = sum(_shortage(p) for p in members)
            result["pending"] += pending
            healthy = sum(topology._ready(p) and p["status"]["phase"] == "Running" for p in members)
            if healthy != ready or pending + ready != desired:
                return dict(result, reason="pods unhealthy or blocked for other reasons")
            # HPA's last observation may predate a traffic drop. Require current
            # Prometheus rates as well, especially before removing capacity.
            if pending and rates[role] > ready * threshold and rate > 0:
                saturated = True
            if (ready == desired == policy["spec"]["maxReplicaCount"]
                    and rate > threshold and rates[role] > desired * threshold):
                at_limit = True
            if pending or desired != minimum or max(rate, rates[role] / desired) > threshold * 0.35:
                idle = False
    except (ValueError, KeyError, TypeError, OSError, IndexError):
        return dict(result, reason="unavailable P3 ownership or metrics")
    if saturated:
        return dict(result, signal="up", reason="insufficient scheduling capacity")
    if proactive:
        try:
            cpu, memory, low = _pressure(call)
        except (ValueError, KeyError, TypeError, OSError, IndexError, AttributeError, OverflowError):
            return dict(result, reason="missing or stale node metrics")
        result.update(cpuPercent=round(cpu, 2), memoryPercent=round(memory, 2))
        if at_limit and not result["pending"] and (cpu >= 75 or memory >= 80):
            return dict(result, signal="up", reason="replica ceiling and node pressure")
        if idle and not low:
            return dict(result, reason="node usage above scale-in threshold")
    if idle:
        return dict(result, signal="down", reason="healthy at minimum replicas")
    return dict(result, reason="within capacity")


def decide(observation, previous, now, up_windows=3, down_windows=12, cooldown=300,
           min_interval=5, max_gap=90):
    """Return (action, next state). Caller records lastChange on completed mutation."""
    if (any(type(v) is not int or v < 1 for v in (up_windows, down_windows))
            or not all(math.isfinite(v) for v in (now, min_interval, max_gap, cooldown))
            or not 0 < min_interval <= max_gap or cooldown < 0):
        raise ValueError("invalid observation window or cooldown")
    previous = previous or {}
    signal = observation["signal"]
    if signal not in ("up", "down", "hold"):
        raise ValueError("invalid capacity signal")
    state = {"lastSample": now, "signal": "hold", "windows": 0}
    if "lastChange" in previous:
        state["lastChange"] = previous["lastChange"]
        if now - state["lastChange"] < cooldown:
            return "hold", state
    delta = now - previous.get("lastSample", now - max_gap)
    if signal == "hold" or delta < 0:
        return "hold", state
    if delta < min_interval:
        return ("hold", dict(previous)) if signal == previous.get("signal") else ("hold", state)
    repeated = delta <= max_gap and signal == previous.get("signal")
    count = previous["windows"] + 1 if repeated else 1
    limit = up_windows if signal == "up" else down_windows
    state.update(signal=signal, windows=min(count, limit))
    return (signal if count >= limit else "hold"), state

"""Workload observation, project HPA backpressure and compute capacity debounce."""
from datetime import datetime, timezone
import hashlib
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
            reasons = message.split("are available:")[-1].strip().rstrip(".").split(",")
            shortage = r"(?:[0-9]+ )?(?:Insufficient (?:cpu|memory)|Too many pods)"
            return (any(re.fullmatch(shortage, s.strip()) for s in reasons)
                    and all(re.fullmatch(shortage + r"|[0-9]+ node\(s\) were unschedulable", s.strip())
                            for s in reasons))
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
    if resource == "business":
        units.update(k=1000, M=1000000)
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


DEFAULT_CPU_PERCENT = 70


def node_pressure(cpu, memory):
    return cpu >= 75 or memory >= 80


def _pressure(call, seats=None, *, project=False):
    """Aggregate only schedulable workers. A missing sample cannot mean idle."""
    inventory = compute_nodes._inventory(call)
    nodes = {n["name"]: obj for n, obj in inventory if n["schedulable"]}
    if seats is not None:
        registered = {s["name"]: (s["uid"], s["ip"]) for s in seats}
        live = {n["name"]: (n["uid"], n["ip"]) for n, _ in inventory if n["ready"]}
        if len(registered) != len(seats) or not registered.items() <= live.items():
            raise ValueError("application node changed")
        if project:
            # Manager placement may explicitly allow tainted mixed nodes.
            nodes = {n["name"]: obj for n, obj in inventory
                     if n["name"] in registered and not n["cordoned"]}
            if len(nodes) != len(seats):
                raise ValueError("application node cordoned")
        else:
            # Standalone KEDA parks workers by cordoning them during drain.
            nodes = {name: obj for name, obj in nodes.items() if name in registered}
    page = json.loads(call("get", "--raw", "/apis/metrics.k8s.io/v1beta1/nodes"))
    if not nodes or page.get("metadata", {}).get("continue"):
        raise ValueError("missing nodes or truncated metrics")
    samples = {row["metadata"]["name"]: row for row in page["items"]}
    if len(samples) != len(page["items"]) or not nodes.keys() <= samples.keys():
        raise ValueError("incomplete or duplicate metrics")
    now = datetime.now(timezone.utc)
    usage, capacity = dict(cpu=0, memory=0), dict(cpu=0, memory=0)
    low = True
    stamps = []
    for name, obj in nodes.items():
        sample = samples[name]
        stamp = datetime.fromisoformat(sample["timestamp"].replace("Z", "+00:00"))
        if not -5 <= (now - stamp).total_seconds() <= 60:
            raise ValueError("stale node metric")
        if sample["metadata"].get("uid", obj["metadata"]["uid"]) != obj["metadata"]["uid"]:
            raise ValueError("stale node identity")
        stamps.append(stamp.timestamp())
        for resource, limit in (("cpu", 35), ("memory", 60)):
            available = _quantity(obj["status"]["allocatable"][resource], resource)
            used = _quantity(sample["usage"][resource], resource)
            if available <= 0:
                raise ValueError("empty node capacity")
            usage[resource] += used
            capacity[resource] += available
            low = low and 100 * used < limit * available
    return (100 * usage["cpu"] / capacity["cpu"], 100 * usage["memory"] / capacity["memory"],
            low, stamps, set(nodes))


def observe(call, namespace, name, proactive=False, *, seats=None):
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
        idle, saturated, at_limit = True, False, {}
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
                at_limit[role] = (members, owned)
            if pending or desired != minimum or max(rate, rates[role] / desired) > threshold * 0.35:
                idle = False
    except (ValueError, KeyError, TypeError, OSError, IndexError):
        return dict(result, reason="unavailable P3 ownership or metrics")
    if saturated:
        return dict(result, signal="up", reason="insufficient scheduling capacity")
    if proactive:
        try:
            cpu, memory, low, stamps, registered = _pressure(call, seats)
        except (ValueError, KeyError, TypeError, OSError, IndexError, AttributeError, OverflowError, RuntimeError):
            return dict(result, reason="missing or stale node metrics")
        result.update(cpuPercent=round(cpu, 2), memoryPercent=round(memory, 2))
        if at_limit and not result["pending"] and node_pressure(cpu, memory):
            # The KEDA External metric is demand, never a CPU observation.
            # An unbound read-only observer has no authority to infer seats.
            if not seats:
                return dict(result, reason="no registered application nodes")
            try:
                if any(p["spec"]["nodeName"] not in registered for p in pods
                       if p["metadata"]["labels"].get(topology.COMPONENT) in metrics.PORTS):
                    return dict(result, reason="unregistered application placement")
                samples = _cpu_samples(call, namespace, selector)
                now = datetime.now(timezone.utc)
                for role, (members, owners) in at_limit.items():
                    measured, times = _application_cpu(namespace, role, members, owners, samples, now)
                    if measured > DEFAULT_CPU_PERCENT:
                        return dict(result, signal="up", reason="application CPU above target at replica ceiling and node pressure high",
                                    component=role, applicationCpuPercent=round(measured, 2),
                                    sampledAt=min(stamps + times), sampleEnd=max(stamps + times))
            except (ValueError, KeyError, TypeError, OSError, IndexError, AttributeError, OverflowError, RuntimeError):
                return dict(result, reason="missing or stale application CPU")
            return dict(result, reason="application CPU below expansion threshold")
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


def _cpu_samples(call, namespace, selector):
    from urllib.parse import quote
    page = json.loads(call("get", "--raw", "/apis/metrics.k8s.io/v1beta1/namespaces/" + namespace +
                          "/pods?labelSelector=" + quote(selector, safe="")))
    samples = {m["metadata"]["name"]: m for m in page["items"]}
    if page.get("metadata", {}).get("continue") or len(samples) != len(page["items"]):
        raise ValueError("incomplete pod metrics")
    return samples


def _application_cpu(namespace, role, members, owners, samples, now):
    """CPU relative to requests for one complete, owned set of running Pods."""
    if not members or len({p["metadata"]["name"] for p in members}) != len(members):
        raise ValueError("missing or duplicate application pods")
    requested = used = 0
    stamps = []
    for pod in members:
        meta = pod["metadata"]
        row = samples.get(meta["name"])
        if (not row or row["metadata"].get("namespace", namespace) != namespace or
                "uid" in row["metadata"] and row["metadata"]["uid"]!=meta["uid"]):
            raise ValueError("missing project CPU samples")
        usage, = row["containers"]
        container, = pod["spec"]["containers"]
        stamp = datetime.fromisoformat(row["timestamp"].replace("Z", "+00:00"))
        created = datetime.fromisoformat(meta["creationTimestamp"].replace("Z", "+00:00"))
        cpu = _quantity(container["resources"]["requests"]["cpu"], "cpu")
        if not (_owner(pod, "ReplicaSet") in owners and not meta.get("deletionTimestamp")
                and topology._ready(pod) and pod["status"]["phase"] == "Running"
                and usage["name"] == container["name"] == role and cpu > 0
                and created <= stamp and -5 <= (now - stamp).total_seconds() <= 60):
            raise ValueError("stale or unrelated application sample")
        requested += cpu
        stamps.append(stamp.timestamp())
        used += _quantity(usage["usage"]["cpu"], "cpu")
    return round(100 * used / requested, 9), stamps


def _project_cpu(call, namespace, name, pair, seats, *, preflight=False):
    """Require both an active HPA and fresh usage for the exact running replicas."""
    selector = f"{topology.INSTANCE}={name},{topology.MANAGER}=supabase-manager"
    replicas = topology._items(call, "replicasets", "-l", selector)
    pods = topology._items(call, "pods", "-l", selector)
    samples = _cpu_samples(call, namespace, selector)
    now = datetime.now(timezone.utc)
    result = {}
    for role in compute_nodes.ROLES:
        dep, hpa = pair[role]
        count = dep["spec"]["replicas"]
        target,threshold,combined=metric_policy(role,hpa["spec"]["metrics"])
        metric=hpa["spec"]["metrics"][-1]
        if not preflight:
            spec, status = hpa["spec"], hpa["status"]
            conditions = {c["type"]: c["status"] for c in status["conditions"]}
            configured, *extra = spec["metrics"]
            observed, *reported_extra = status["currentMetrics"]
            if len(extra)!=len(reported_extra) or len(extra)>1:
                raise ValueError("incomplete HPA business metrics")
            if combined:
                if observed["type"]!="Pods" or observed["pods"]["metric"]!=metric["pods"]["metric"]:
                    raise ValueError("conflicting HPA pressure selector")
                pressure=_quantity(observed["pods"]["current"]["averageValue"],"business")
                reported=round(target*pressure/100,3)
            else:
                if observed["type"]!="Resource" or observed["resource"]["name"]!="cpu":
                    raise ValueError("unexpected HPA CPU sample")
                reported = observed["resource"]["current"]["averageUtilization"]
            if not (all(conditions.get(k) == "True" for k in ("AbleToScale", "ScalingActive"))
                    and status["currentReplicas"] == status["desiredReplicas"] == count
                    and len(seats) <= spec.get("minReplicas", 1) <= count <= spec["maxReplicas"] <= 8
                    and type(reported) in ((int,float) if combined else (int,)) and reported >= 0):
                raise ValueError("application HPA inactive or changing")
        owners = {r["metadata"]["uid"] for r in replicas if not r["metadata"].get("deletionTimestamp") and _owner(r, "Deployment") == dep["metadata"]["uid"]}
        members = [p for p in pods if p["metadata"]["labels"].get(topology.COMPONENT) == role]
        if len(members) != count or (not preflight and
                {p["spec"]["nodeName"] for p in members} != {s["name"] for s in seats}):
            raise ValueError("application pods changing")
        measured, stamps = _application_cpu(namespace, role, members, owners, samples, now)
        if threshold is not None:
            values = business_samples(call,namespace,name,role,members,BUSINESS[role][0])
            if combined:
                identifier=metric["pods"]["metric"]
                normalized=business_samples(call,namespace,name,role,members,identifier["name"],
                                            selector_labels=identifier["selector"]["matchLabels"])
                if len(set(normalized))!=1:
                    raise ValueError("inconsistent pressure measurements")
        if preflight:
            continue
        result[role] = dict(replicas=count, minimum=spec.get("minReplicas", 1), maximum=spec["maxReplicas"],
                            target=target, reported=reported, measured=round(measured, 2),
                            sampledAt=min(stamps), sampleEnd=max(stamps))
        if combined:
            result[role].update(business=sum(values)/count,businessTarget=threshold,pressure=pressure,
                                measuredPressure=normalized[0])
        elif threshold is not None:
            row, = reported_extra
            if row["type"]!="Pods" or row["pods"]["metric"]!=metric["pods"]["metric"]:
                raise ValueError("unexpected HPA business metric")
            result[role].update(business=max(sum(values)/count,_quantity(row["pods"]["current"]["averageValue"],"business")),
                                businessTarget=threshold)
    return result


def project_observe(call, namespace, name, anchor, operation, workers, proactive, controls=None):
    """Manager HPA mode is explicitly selected. Never fall back to unrelated KEDA metrics."""
    import project_balance
    result = dict(signal="hold", reason="application autoscaler or placement unavailable")
    try:
        pair, seats = project_balance.ess_inspect(call, namespace, name, anchor, operation=operation)
        if not all(any(all(w[k] == s[k] for k in ("name", "ip", "uid")) for s in seats) for w in workers):
            return dict(result, reason="ESS worker missing from project placement")
        if controls is not None:
            # Reuse the exact ownership/placement-checked snapshot. Recovery
            # needs no CPU samples, only a healthy writer and a valid target.
            controls.update(pair)
        stats = _project_cpu(call, namespace, name, pair, seats)
        result.update(applications=stats, hosts=len(seats))
        if any(len(seats) >= v["maximum"] for v in stats.values()):
            result.update(reason="no replica headroom for another host")
        else:
            hot = [role for role, v in stats.items() if v["replicas"] == v["maximum"]
                   # Business pressure may scale Pods, but never buy a host on its own.
                   and min(v["reported"], v["measured"]) > v["target"]]
            if proactive and hot:
                role = hot[0]
                cpu, memory, _, node_times, _ = _pressure(call, seats, project=True)
                stamps = [*node_times, stats[role]["sampledAt"], stats[role]["sampleEnd"]]
                result.update(cpuPercent=round(cpu,2),memoryPercent=round(memory,2))
                if not node_pressure(cpu, memory):
                    return dict(result, reason="replica ceiling without node pressure")
                return dict(result, signal="up", component=role, sampledAt=min(stamps), sampleEnd=max(stamps),
                            reason="application CPU above target at replica ceiling and node pressure high")
            result.update(reason="within application capacity")
        if all(v.get("business",0) < v.get("businessTarget",1)*.35 and v["replicas"] == v["minimum"] and max(v["reported"], v["measured"]) < v["target"] * .35
               for v in stats.values()):
            return dict(result, signal="down", sampledAt=min(v["sampledAt"] for v in stats.values()),
                        reason="both applications idle at minimum")
        return result
    except (ValueError, KeyError, TypeError, OSError, IndexError, AttributeError, OverflowError, RuntimeError):
        return result


def _pool_sample(call, namespace, name, operation, *, extra_clients=0):
    """Follow the writer Service across failover. Never scrape a standby by prefix."""
    import ipaddress
    from cluster_join import OWNER
    ref = name + "-pg"
    items = topology._items(call, "services,endpointslices.discovery.k8s.io")
    service, = [o for o in items if o["kind"] == "Service" and o["metadata"]["name"] == ref]
    meta = service["metadata"]
    if (meta["namespace"] != namespace or meta["name"] != ref or meta.get("deletionTimestamp")
            or meta["annotations"][OWNER] != operation or not meta["uid"]
            or not service["spec"].get("selector") or service["spec"]["type"] != "ClusterIP"):
        raise ValueError("unexpected database Service")
    page, = [p for p in items if p["kind"] == "EndpointSlice" and p["addressType"] == "IPv4"
             and p["metadata"]["namespace"] == namespace and p.get("endpoints")
             and p["metadata"]["labels"].get("kubernetes.io/service-name") == ref]
    owner, = [o for o in page["metadata"]["ownerReferences"] if o.get("controller")]
    endpoint, = page["endpoints"]
    target = endpoint["targetRef"]
    if (owner["kind"] != "Service" or owner["uid"] != meta["uid"]
            or page["metadata"].get("deletionTimestamp") or target["kind"] != "Pod"
            or target["namespace"] != namespace or not target["uid"]
            or endpoint["conditions"].get("ready") is not True or endpoint["conditions"].get("terminating")
            or not any(p["name"] == "metrics" and p["port"] == 9187 for p in page["ports"])):
        raise ValueError("database endpoint not stable")
    address, = endpoint["addresses"]
    ip = ipaddress.IPv4Address(address)
    if not any(ip in network for network in compute_nodes.PRIVATE):
        raise ValueError("unexpected database address")
    raw = topology.node_get(call,str(ip),9187,"/metrics",timeout=2,limit=32768)
    fields = {"sbi_pg_up", "sbi_pool_up", "sbi_pool_waiting",
              "sbi_pool_transactions_total", "sbi_pool_wait_seconds_total",
              "sbi_pg_max_connections", "sbi_pg_connections", "sbi_pg_streaming_replicas",
              "sbi_pool_backends", "sbi_pool_backend_limit", "sbi_pool_clients"}
    reserved_key = "sbi_pg_reserved_connections"
    values = {}
    for line in raw.decode().splitlines():
        key, _, value = line.partition(" ")
        if key in fields or key == reserved_key:
            if key in values or not re.fullmatch(r"[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?", value):
                raise ValueError("invalid database metric")
            values[key] = float(value)
    reserved = values.pop(reserved_key,None)
    if (fields != values.keys() or values["sbi_pg_up"] != 1 or values["sbi_pool_up"] != 1
            or not all(math.isfinite(x) for x in values.values())
            or not values["sbi_pool_waiting"].is_integer()
            or not values["sbi_pool_transactions_total"].is_integer()):
        raise ValueError("incomplete database metrics")
    import v3_pool
    if (any(not v.is_integer() for k,v in values.items() if k!="sbi_pool_wait_seconds_total")
            or values["sbi_pool_backend_limit"] != v3_pool.MAX_BACKENDS
            or values["sbi_pool_backends"] > v3_pool.MAX_BACKENDS
            or type(extra_clients) is not int or extra_clients < 0
            or values["sbi_pool_clients"]+extra_clients >= v3_pool.MAX_CLIENTS-1):
        raise ValueError("database capacity conflict")
    # The exporter reports all clients, including PgBouncer's server connections.
    direct = max(0, int(values["sbi_pg_connections"] - values["sbi_pool_backends"]))
    if reserved is None:
        # Pre-upgrade exporters lack this field. Read only settings from the
        # already bound original writer. A promoted or replaced target must wait.
        import core_pg
        dep = json.loads(call("get","deployment/"+ref,"-o","json"))
        if (dep["metadata"]["annotations"][OWNER] != operation or dep["metadata"].get("deletionTimestamp")
                or not service["spec"]["selector"].items() <= dep["spec"]["template"]["metadata"]["labels"].items()):
            raise ValueError("legacy writer binding changed")
        raw = core_pg.sql(call,ref,"supabase_admin","""SELECT current_setting('superuser_reserved_connections')::int
            + coalesce(current_setting('reserved_connections',true)::int,0) WHERE NOT pg_is_in_recovery()""")
        if not raw.isdecimal():
            raise ValueError("unknown database reserves")
        reserved = int(raw)
    elif not reserved.is_integer() or not math.isfinite(reserved):
        raise ValueError("invalid database reserves")
    v3_pool.backend_budget(int(values["sbi_pg_max_connections"]), int(reserved), direct,
                           int(values["sbi_pg_streaming_replicas"]))
    return dict(uid=target["uid"], waiting=int(values["sbi_pool_waiting"]),
                transactions=int(values["sbi_pool_transactions_total"]), seconds=values["sbi_pool_wait_seconds_total"])


def guard_project(call, namespace, name, operation, observation, previous, now):
    """Counter deltas detect queues that cleared between polls. No cloud calls here."""
    import http.client
    try:
        state = _pool_sample(call, namespace, name, operation)
    except (ValueError, KeyError, IndexError, TypeError, AttributeError, OSError, RuntimeError, http.client.HTTPException):
        return dict(observation, signal="hold", reason="writer pool metrics unavailable",
                    database=dict(status="unknown")), {}
    state.update(at=now, recovery=0)
    wait = None
    if (previous.get("uid") == state["uid"] and 0 <= now-previous["at"] <= 90
            and state["transactions"] >= previous["transactions"] and state["seconds"] >= previous["seconds"]):
        delta = state["transactions"] - previous["transactions"]
        wait = 1000 * (state["seconds"] - previous["seconds"]) / max(delta, 1)
        if not math.isfinite(wait):
            return dict(observation, signal="hold", reason="invalid pool counters", database=dict(status="unknown")), {}
    if state["waiting"] or (wait is not None and wait >= 2):
        status = "queued"
    elif wait is None:
        status = "baseline"
    elif previous.get("recovery", 0) < 2:
        state["recovery"] = previous.get("recovery", 0) + int(now - previous["at"] >= 5 and wait < 1)
        if wait >= 1:
            state["recovery"] = 0
        status = "recovering" if state["recovery"] < 2 else "healthy"
    else:
        state["recovery"] = 2
        status = "healthy"
    result = dict(observation, database=dict(status=status, waiting=state["waiting"],
                                            meanWaitMs=None if wait is None else round(wait, 3)))
    if wait is not None and 5 <= now - previous["at"] <= 20:
        result["database"]["transactionsPerSecond"] = round(delta / (now - previous["at"]), 2)
    if status != "healthy":
        result.update(signal="hold", reason="writer pool " + status)
    return result, state


PRESSURE = "supabase-manager.io/writer-pressure"


def guard_rest_growth(call, name, operation, controls, result, preview, *, fast=False, grace=False):
    """Tune growth only. The annotation and policy change commit together.

    Bind recovery to this controller, HPA UID and exact frozen spec so that
    restarts, manual edits and replacement objects cannot steal ownership.
    """
    result["restGrowth"] = "unavailable"
    if "rest" not in controls:
        return
    _, hpa = controls["rest"]
    spec, meta = hpa["spec"], hpa["metadata"]
    target = name + "-rest"
    up = spec.get("behavior", {}).get("scaleUp", {})
    if (not meta.get("uid") or not meta.get("resourceVersion") or meta["name"] != target
            or spec.get("scaleTargetRef") != dict(apiVersion="apps/v1", kind="Deployment", name=target)
            or not up):
        return
    policy = up.get("selectPolicy", "Max")
    marker = meta["annotations"].get(PRESSURE)
    status = result["database"]["status"]
    path = "/metadata/annotations/" + PRESSURE.replace("/", "~1")
    field = "/spec/behavior/scaleUp/selectPolicy"
    patch = [dict(op="test", path="/metadata/"+k, value=meta[k]) for k in ("uid", "resourceVersion")]

    owner = hashlib.sha256(json.dumps([operation, meta["uid"]]).encode()).hexdigest() + "."

    def stamp(frozen):
        return owner + hashlib.sha256(json.dumps(frozen, sort_keys=True).encode()).hexdigest()

    # Only the known Manager defaults are reversible. The native HPA still
    # decides the replica count and target. Never change scale-down behavior.
    def timing(window, period):
        return dict(up, stabilizationWindowSeconds=window,
                    policies=[dict(type="Pods", value=1, periodSeconds=period)])

    def modified(new_up):
        return dict(spec, behavior=dict(spec["behavior"], scaleUp=new_up))

    normal = timing(15, 30)
    accelerated = timing(0, 15)
    stats = result.get("applications", {}).get("rest")
    room = stats and stats["replicas"] < stats["maximum"]
    # Pod metrics can lead HPA status by one sync cycle. Arm the faster
    # policy before the target is crossed, but never force replica changes.
    # A sudden transaction burst can precede the first metrics-server CPU
    # sample. Only arm faster timing; the HPA alone decides whether to grow.
    burst = result["database"].get("transactionsPerSecond", 0) >= 40
    hot = (fast and status == "healthy" and room
           and (burst or stats["measured"] >= .7 * stats["target"]))
    scale_path = "/spec/behavior/scaleUp"

    if policy == "Disabled":
        if marker != stamp(spec):
            result["restGrowth"] = "external"
            return
        result.update(restGrowth="frozen", signal="hold", reason="REST growth held for writer recovery")
        if status != "healthy":
            return
        patch.extend([dict(op="remove", path=path), dict(op="replace", path=field, value="Max")])
        action = "restore"
    elif policy == "Max" and up in (normal, accelerated):
        active = up == accelerated
        result["restGrowth"] = "accelerated" if active else "normal"
        if active and marker != stamp(spec):
            result["restGrowth"] = "external"
            return
        if not active and marker is not None:
            if not isinstance(marker, str) or not marker.startswith(owner):
                result["restGrowth"] = "external"
                return
            patch.append(dict(op="remove", path=path))
            action = "clear"
        elif status == "queued" and (room or active):
            frozen = dict(normal, selectPolicy="Disabled")
            patch.append(dict(op="add", path=path, value=stamp(modified(frozen))))
            patch.append(dict(op="replace", path=scale_path, value=frozen) if active else
                         dict(op="add", path=field, value="Disabled"))
            action = "freeze"
        elif hot and not active:
            patch.extend([dict(op="add", path=path, value=stamp(modified(accelerated))),
                          dict(op="replace", path=scale_path, value=accelerated)])
            action = "accelerate"
        elif active and grace and not stats and status == "healthy":
            result["restGrowth"] = "grace"
            return
        elif active and not hot:
            patch.extend([dict(op="remove", path=path),
                          dict(op="replace", path=scale_path, value=normal)])
            action = "normalize"
        else:
            return
    else:
        result["restGrowth"] = "external"
        return
    result["restGrowth"] = action
    if not preview:
        resource = "horizontalpodautoscaler/" + target

        def apply():
            call("patch", resource, "--type=json", "-p", json.dumps(patch), "-o", "json")

        try:
            apply()
        except ValueError:
            # HPA status changes resourceVersion during sampling. Retry once
            # only for unchanged inputs. Never replay across a scaling decision.
            fresh = json.loads(call("get", resource, "-o", "json"))
            current = fresh["metadata"]
            if (not current.get("resourceVersion") or current["resourceVersion"] == meta["resourceVersion"]
                    or any(current.get(k) != meta.get(k) for k in
                           ("uid", "generation", "annotations", "labels", "deletionTimestamp"))
                    or fresh.get("spec") != spec or any(
                        fresh.get("status", {}).get(k) != hpa.get("status", {}).get(k)
                        for k in ("currentReplicas", "desiredReplicas"))):
                raise
            patch[1]["value"] = current["resourceVersion"]
            apply()


def prewarm_rest(call, name, operation, controls, result, preview):
    """Admit one extra REST pod at burst onset. Never change the HPA floor."""
    from cluster_join import OWNER
    db = result.get("database", {})
    stats = result.get("applications", {}).get("rest")
    if (result.get("restGrowth") not in ("accelerate", "restore") or db.get("status") != "healthy"
            or db.get("transactionsPerSecond", 0) < 40 or not stats
            or stats["replicas"] != stats["minimum"] or stats["minimum"] >= stats["maximum"]):
        return
    dep, hpa = controls["rest"]
    target = name + "-rest"
    meta = dep["metadata"]
    current = stats["minimum"]
    if (meta.get("name") != target or not meta.get("uid") or not meta.get("resourceVersion")
            or meta.get("annotations", {}).get(OWNER) != operation or dep["spec"].get("paused")
            or hpa["metadata"].get("annotations", {}).get(OWNER) != operation
            or dep["spec"]["replicas"] != current or dep.get("status", {}).get("readyReplicas") != current):
        return
    result["restPrewarm"] = current + 1
    if preview:
        return
    # A simultaneous HPA change or rollout wins. Do not retry the scale write.
    patch = [dict(op="test", path="/metadata/"+key, value=meta[key]) for key in ("uid", "resourceVersion")]
    patch.extend([dict(op="test", path="/spec/replicas", value=current),
                  dict(op="replace", path="/spec/replicas", value=current + 1)])
    resource = "deployment/" + target
    try:
        call("patch", resource, "--type=json", "-p", json.dumps(patch), "-o", "json")
    except ValueError:
        fresh = json.loads(call("get", resource, "-o", "json"))
        if (fresh["metadata"]["uid"] != meta["uid"] or fresh["spec"]["replicas"] <= current
                or fresh["metadata"].get("annotations", {}).get(OWNER) != operation):
            raise
        result.pop("restPrewarm")
        result["restAlreadyScaled"] = fresh["spec"]["replicas"]

# Explicit, per-Pod custom.metrics.k8s.io contract. Do not infer request
# counters from CPU, database connections or the number of open sockets.
BUSINESS = {"rest": ("sbi_rest_rps","restRps"), "functions": ("sbi_functions_active","functionsActive")}
OBSERVATIONS = {**BUSINESS,"storage":("sbi_storage_queue","storageQueue"),
                "realtime":("sbi_realtime_connections","realtimeConnections")}


def business_metric(role, target):
    return dict(type="Pods",pods=dict(metric=dict(name=BUSINESS[role][0]),
                target=dict(type="AverageValue",averageValue=str(target))))


def business_target(role, metric):
    raw = metric["pods"]["target"]["averageValue"]
    if not re.fullmatch(r"[1-9][0-9]{0,5}k?",raw) or metric != business_metric(role,raw):
        raise ValueError("unmanaged HPA metric")
    target = int(raw.removesuffix("k")) * (1000 if raw.endswith("k") else 1)
    if target > 100000:
        raise ValueError("invalid business target")
    return target


def pressure_metric(role,cpu,demand):
    if (role not in BUSINESS or type(cpu) is not int or not 30<=cpu<=90
            or type(demand) is not int or not 1<=demand<=100000):
        raise ValueError("invalid pressure target")
    labels={"cpu-target":str(cpu),"demand-target":str(demand)}
    return dict(type="Pods",pods=dict(metric=dict(name="sbi_"+role+"_pressure",selector=dict(matchLabels=labels)),
                                     target=dict(type="AverageValue",averageValue="100")))


def metric_policy(role,metrics):
    """Accept exact installer shapes. Preserve older independent metrics until a new preview."""
    first,*extra=metrics
    if first["type"]=="Pods":
        labels=first["pods"]["metric"]["selector"]["matchLabels"]
        cpu,demand=int(labels["cpu-target"]),int(labels["demand-target"])
        if metrics!=[pressure_metric(role,cpu,demand)]:
            raise ValueError("conflicting pressure policy")
        return cpu,demand,True
    cpu=first["resource"]["target"]["averageUtilization"]
    if (type(cpu) is not int or not 30<=cpu<=90 or len(extra)>1 or
            first!=dict(type="Resource",resource=dict(name="cpu",target=dict(type="Utilization",averageUtilization=cpu)))):
        raise ValueError("unexpected CPU policy")
    return cpu,business_target(role,extra[0]) if extra else None,False


def business_samples(call, namespace, name, role, pods, metric, labels=None,selector_labels=None):
    from urllib.parse import quote
    selector = f"{topology.INSTANCE}={name},{topology.COMPONENT}={role},{topology.MANAGER}=supabase-manager"
    if labels:
        selector = ",".join(f"{k}={v}" for k,v in sorted(labels.items()))
    path = f"/apis/custom.metrics.k8s.io/v1beta1/namespaces/{namespace}/pods/*/{metric}?labelSelector="
    path+=quote(selector,safe="")
    if selector_labels:
        path+="&metricLabelSelector="+quote(",".join(f"{k}={v}" for k,v in sorted(selector_labels.items())),safe="")
    page = json.loads(call("get","--raw",path))
    expected = {p["metadata"]["name"]:p["metadata"] for p in pods}
    if not expected or len(expected)!=len(pods) or page.get("metadata",{}).get("continue"):
        raise ValueError("incomplete business samples")
    now = datetime.now(timezone.utc)
    values = []
    for row in page["items"]:
        obj = row["describedObject"]
        meta = expected.pop(obj["name"],None)
        # Python 3.9 only parses three or six fractional digits.
        raw = re.sub(r"\.([0-9]{1,9})(?=Z$|[+-][0-9]{2}:[0-9]{2}$)",
                     lambda m: "." + m[1].ljust(6,"0")[:6],row["timestamp"])
        stamp = datetime.fromisoformat(raw.replace("Z","+00:00"))
        if (not meta or obj["kind"]!="Pod" or obj["namespace"]!=namespace or obj["uid"]!=meta["uid"]
                or selector_labels and row.get("selector")!={"matchLabels":selector_labels}
                or row["metricName"]!=metric or meta.get("deletionTimestamp")
                or not -5 <= (now-stamp).total_seconds() <= 60
                or stamp < datetime.fromisoformat(meta["creationTimestamp"].replace("Z","+00:00"))):
            raise ValueError("stale or unrelated business metric")
        values.append(_quantity(row["value"],"business"))
    if expected:
        raise ValueError("missing business samples")
    return values

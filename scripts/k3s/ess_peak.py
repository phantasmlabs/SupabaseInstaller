"""Optional fast response for a cold single-anchor ESS pool."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import shutil
import tarfile
import time

import autoscale
import bundle
import capacity
import compute_nodes as nodes
import ess_stage
import metrics
import scaling
import topology
from ecs import require


def prepare(root, digest):
    """Derive a worker-only Docker save archive from the pinned offline bundle."""
    ess_stage.verify(digest)
    source = ess_stage.ROOT / "offline"
    dest = root / "offline"
    dest.mkdir(mode=0o700)
    manifest = json.loads((source / "manifest.json").read_bytes())
    for name in bundle.assets("amd64"):
        shutil.copyfile(source / name, dest / name)
    needed = set(nodes.ROLES.values())
    with tarfile.open(source / "workloads.tar", "r:") as src, tarfile.open(dest / "workloads.tar", "w") as target:
        images = json.load(src.extractfile("manifest.json"))
        selected = [im for im in images if needed.intersection(im["RepoTags"])]
        require(len(selected) == len(needed) and {tag for im in selected for tag in im["RepoTags"]} == needed,
                "missing or ambiguous worker images")
        files = {f for im in selected for f in [im["Config"], *im["Layers"]]}
        for name in sorted(files):
            member = src.getmember(name)
            require(member.isfile(), "unexpected image archive entry")
            target.addfile(member, src.extractfile(member))
        import io
        raw = json.dumps(selected, sort_keys=True).encode()
        info = tarfile.TarInfo("manifest.json")
        info.size = len(raw)
        target.addfile(info, io.BytesIO(raw))
    manifest["files"]["workloads.tar"] = bundle.transfer(dest / "workloads.tar")
    raw = bundle.encode(manifest)
    (dest / "manifest.json").write_bytes(raw)
    derived = hashlib.sha256(raw).hexdigest()
    bundle.verify(argparse.Namespace(arch="amd64", bundle=dest, digest=derived))
    return derived


def counters(call, ns, app):
    selector = ",".join(k + "=" + v for k, v in metrics.selector(app).items())
    pods = topology._items(call, "pods", "-l", selector)
    require(len(pods) == metrics.METERS, "incomplete meter inventory")
    reads = {}
    for pod in pods:
        meta = pod["metadata"]
        require(topology._ready(pod) and not meta.get("deletionTimestamp")
                and pod["spec"]["containers"][0]["image"] == metrics.ENVOY, "unstable meter")
        path = f'/api/v1/namespaces/{ns}/pods/http:{meta["name"]}:9902/proxy/stats/prometheus'
        values = re.findall(rb'^envoy_cluster_upstream_rq_total\{envoy_cluster_name="rest"\} (\d+)\s*$', call("get", "--raw", path), re.M)
        require(len(values) == 1, "missing REST counter")
        reads[meta["uid"]] = int(values[0])
    cpu = list(map(int, Path("/proc/stat").read_text().splitlines()[0].split()[1:9]))
    return time.monotonic(), reads, sum(cpu), sum(cpu[3:5])


def burst(before, after, threshold):
    t, counts, total, idle = before
    now, current, new_total, new_idle = after
    require(0.8 <= now-t <= 6 and len(counts) == metrics.METERS and counts.keys() == current.keys()
            and all(current[k] >= v for k, v in counts.items())
            and new_total > total and 0 <= new_idle-idle <= new_total-total, "invalid burst window")
    rps = (sum(current.values())-sum(counts.values()))/(now-t)
    cpu = 100*(1-(new_idle-idle)/(new_total-total))
    return rps > threshold and cpu >= 75, round(rps, 1), round(cpu, 1)


def threshold(call, ns, app):
    scaling.controllers(call, ns, app, ready=True)
    dep, _, owned, routed = autoscale.binding(call, app, "rest")
    spec = dep["spec"]["template"]["spec"]
    require(owned and routed and not dep["spec"].get("paused") and
            not dep["metadata"].get("annotations", {}).get(topology.PLACEMENT) and
            not any(spec.get(k) for k in ("nodeSelector", "affinity", "nodeName")), "fixed REST placement")
    policy = autoscale.get(call, "scaledobject.keda.sh/"+app+"-rest")["spec"]
    trigger, = policy["triggers"]
    meta = trigger["metadata"]
    require(trigger["type"] == "prometheus" and meta["query"] == metrics.query(app, "rest")
            and meta["serverAddress"] == metrics.address(ns, app) and meta["ignoreNullValues"] == "false"
            and int(meta["threshold"]) > 0, "unexpected REST policy")
    return policy["maxReplicaCount"] * int(meta["threshold"])


def spread(call, ns, app, worker, anchor):
    """If all replicas already landed on the anchor, request one guarded eviction."""
    require(nodes.verify(call, worker["name"], worker["ip"], worker["uid"])["schedulable"], "worker not ready")
    threshold(call, ns, app)
    dep = autoscale.get(call, "deployment/"+app+"-rest")
    spec, status = dep["spec"], dep["status"]
    n = spec["replicas"]
    if n < 3 or status["observedGeneration"] != dep["metadata"]["generation"] or any(
            status.get(k) != n for k in ("replicas","readyReplicas","availableReplicas","updatedReplicas")):
        return False
    selector = ",".join(k+"="+v for k,v in spec["selector"]["matchLabels"].items())
    pods = topology._items(call, "pods", "-l", selector)
    if len(pods) != n or not all(p["spec"].get("nodeName") == anchor and topology._ready(p)
                                  and not p["metadata"].get("deletionTimestamp") for p in pods):
        return False
    owner = nodes._owner(pods[0], "ReplicaSet")
    rs = autoscale.get(call, "replicaset/"+owner["name"])
    require(rs["metadata"]["uid"] == owner["uid"] and capacity._owner(rs, "Deployment") == dep["metadata"]["uid"]
            and all(nodes._owner(p, "ReplicaSet")["uid"] == owner["uid"] and
                    p["spec"]["containers"][0]["image"] == nodes.ROLES["rest"] for p in pods), "foreign REST pod")
    pod = max(pods, key=lambda p:p["metadata"]["creationTimestamp"])["metadata"]
    eviction = dict(apiVersion="policy/v1",kind="Eviction",metadata=dict(name=pod["name"],namespace=ns),
                    deleteOptions=dict(preconditions={k:pod[k] for k in ("uid","resourceVersion")}))
    call("create","--raw",f'/api/v1/namespaces/{ns}/pods/{pod["name"]}/eviction',"-f","-",body=json.dumps(eviction).encode())
    return True


class Detector:
    def __init__(self, call, ns, app):
        self.args = call, ns, app
        self.limit = threshold(*self.args)
        self.previous = counters(*self.args)
        self.streak = 0

    def poll(self):
        before = self.previous
        self.previous = counters(*self.args)
        try:
            high, rate, cpu = burst(before, self.previous, self.limit)
        except ValueError:
            self.streak = 0
            raise
        self.streak = self.streak + 1 if high else 0
        return dict(action="sampling", rps=rate, cpu=cpu, windows=self.streak)

    def tick(self, pool, now):
        if pool.data["pending"] or pool.data["workers"]:
            return pool.tick(now)
        sample = self.poll()
        if self.streak < 3 or now-pool.data["history"].get("lastChange", 0) < pool.cfg.get("cooldown", 300):
            return sample
        call, ns, app = self.args
        live, = nodes.discover(call)
        anchor = pool.cfg["anchor"]
        require(live["control"] and live["ready"] and live["schedulable"] and
                all(live[k] == anchor[k] for k in ("name","ip","uid")), "anchor changed")
        require(threshold(call, ns, app) == self.limit and not pool.data.get("paused"), "policy changed")
        # Burst counters can wake the regular controller, never reserve a host.
        return pool.tick(now)


def record_traffic(cloud, worker, identity, path):
    """Read connection counts only, over a second pinned connection."""
    import subprocess
    import tempfile
    key = cloud.worker_key(worker["id"], worker["ip"])
    with tempfile.NamedTemporaryFile(mode="w") as hosts, path.open("x") as out:
        hosts.write(worker["ip"]+" "+key+"\n")
        hosts.flush()
        probe = """set -eu
test "$(cat /var/lib/cloud/data/instance-id)" = %s
for i in $(seq 1 100); do
  for pid in $(pgrep -x postgrest || true); do
    awk -v pid="$pid" '$1=="eth0:" {rx=$2;tx=$10} $2 ~ /:0BB8$/ && $4=="01" {n++}
      END{if(rx && tx) print pid,n+0,rx,tx}' /proc/$pid/net/dev /proc/$pid/net/tcp* || true
  done
  sleep 1
done""" % worker["id"]
        with subprocess.Popen(["ssh", "-F", "/dev/null", "-oBatchMode=yes", "-oIdentitiesOnly=yes",
                        "-oStrictHostKeyChecking=yes", "-oUserKnownHostsFile="+hosts.name,
                        "-oGlobalKnownHostsFile=/dev/null", "-oConnectTimeout=5", "-i", identity,
                        "-oServerAliveInterval=5", "-oServerAliveCountMax=2", "root@"+worker["ip"], probe], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                       stderr=subprocess.DEVNULL, text=True) as process:
            for line in process.stdout:
                print(time.time(), line.strip(), file=out, flush=True)


def same_peak(root):
    """Correlate A-clock samples with the actual staircase, excluding warmup and cooldown."""
    lines = (root/"demand.log").read_text().splitlines()
    stamps = list(map(float, (root/"demand.times").read_text().splitlines()))
    require(len(lines) == len(stamps) and lines[-1] == "CLEAN", "incomplete benchmark")
    rows = [(json.loads(line), stamp) for line, stamp in zip(lines, stamps) if line.startswith("{")]
    require([row["n"] for row, _ in rows] == [12, 96, 192, 384, 768, 1536, 12], "different staircase")
    orders = sum(row["writes"] for row, _ in rows)
    require(orders > 0 and f"AUDIT {orders}|0|{orders}" in lines, "order audit mismatch")
    start, end = rows[0][1], rows[-2][1]
    previous = {}
    active = 0
    for line in (root/"traffic.log").read_text().splitlines():
        stamp, pid, count, rx, tx = line.split()
        now = float(stamp)
        if not start < now < end or int(count) < 5:
            continue
        if pid in previous:
            before, received, sent = previous[pid]
            if 0.5 < now-before < 3 and int(rx)-received > 16384 and int(tx)-sent > 16384:
                active += 1
        previous[pid] = now, int(rx), int(tx)
    return dict(shared=active >= 2, activeIntervals=active, orders=orders)

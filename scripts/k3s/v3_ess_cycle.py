"""One authorized V3 REST burst. Never retry a purchase or change the pinned primary."""
import argparse
import base64
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import ssl
import stat
import subprocess
import sys
import tempfile
import threading
import time
from contextlib import contextmanager
from datetime import datetime, timezone

sys.path.insert(0, str(Path(__file__).resolve().parent))
import topology
import capacity
from ess_cycle import c, ceiling, emit, ess_peak, require, short_token


def deployment(pool, role, label=False):
    call = pool.call
    target = "deployment/" + pool.app + "-" + role
    obj = json.loads(call("get", target, "-o", "json"))
    meta, spec = obj["metadata"], obj["spec"]
    labels = {"app.kubernetes.io/instance": pool.app, "app.kubernetes.io/component": role,
              "app.kubernetes.io/managed-by": "supabase-manager"}
    template = spec["template"]
    pod = template["spec"]
    container, = pod["containers"]
    require(spec["selector"] == {"matchLabels": labels} and labels.items() <= template["metadata"]["labels"].items()
            and pod["nodeName"] == pool.cfg["anchor"]["name"] and container["image"] == c.nodes.ROLES[role]
            and obj["status"]["availableReplicas"] == spec["replicas"] == 1
            and all(meta.get("labels", {}).get(k, v) == v for k, v in labels.items()), "unexpected V3 deployment")
    if label and not labels.items() <= meta.get("labels", {}).items():
        patch = {"metadata": {"resourceVersion": meta["resourceVersion"], "labels": labels}}
        call("patch", target, "--type=merge", "-p", json.dumps(patch))
    return template


def reload_schema(pod):
    # Pooled PostgREST has LISTEN disabled. Signal only the verified local container.
    status, = pod["status"]["containerStatuses"]
    require(status["name"] == "rest" and status["ready"], "REST unavailable")
    cid = status["containerID"].split("containerd://")[1]
    pid = json.loads(subprocess.check_output(["k3s", "crictl", "inspect", cid], timeout=15))["info"]["pid"]
    proc = Path("/proc") / str(pid)
    require(pid > 1 and (proc/"comm").read_text().strip() == "postgrest" and cid in (proc/"cgroup").read_text(),
            "unexpected REST process")
    os.kill(pid, signal.SIGUSR1)


def response_count(rows, ip):
    # The bridge and veth see different destination tuples after reverse NAT.
    # The same payload retains its TCP sequence range and acknowledgement.
    return len({match.groups() for line in rows if ip+".3000 > " in line
                if (match := re.search(r"seq (\d+:\d+), ack (\d+),", line))})


class Traffic:
    def __init__(self, pool, host):
        self.host, self.call = host, pool.call
        secret = json.loads(self.call("get", "secret/" + pool.app + "-storage-keys", "-o", "json"))
        self.key = base64.b64decode(secret["data"]["anon"]).decode()
        selector = "app.kubernetes.io/component=rest,app.kubernetes.io/instance=" + pool.app
        self.primary, = json.loads(self.call("get", "pods", "-l", selector, "-o", "json"))["items"]
        require(self.primary["spec"]["nodeName"] == pool.cfg["anchor"]["name"], "wrong REST anchor")
        self.pg = "deploy/" + pool.app + "-pg"
        self.table = "sbi_products_" + secrets.token_hex(8)
        self.ok = self.failed = 0
        self.stop = threading.Event()
        self.ctx = ssl.create_default_context()

    def sql(self, query):
        self.call("exec", "-i", self.pg, "-c", "postgres", "--", "psql", "-Xq", "-v", "ON_ERROR_STOP=1",
                  "-h", "/tmp", "-U", "supabase_admin", "-d", "postgres", body=query.encode())

    def read(self):
        sku = secrets.randbelow(128) + 1
        conn = http.client.HTTPSConnection(self.host, timeout=4, context=self.ctx)
        try:
            conn.sock = self.ctx.wrap_socket(socket.create_connection(("127.0.0.1", 443), timeout=4),
                                             server_hostname=self.host)
            conn.request("GET", f"/rest/v1/{self.table}?sku=eq.{sku}&select=sku,cents",
                         headers={"apikey": self.key, "Authorization": "Bearer " + self.key})
            response = conn.getresponse()
            require(response.status == 200 and json.loads(response.read()) == [{"sku": sku, "cents": sku * 100}],
                    "product lookup failed: " + str(response.status))
        finally:
            conn.close()

    def pump(self):
        while not self.stop.wait(.035):
            try:
                self.read()
                self.ok += 1
            except (ValueError, OSError, http.client.HTTPException):
                self.failed += 1

    @contextmanager
    def responses(self, *ips):
        # Filter in kernel. Only parse packet metadata, never log headers, tokens or payload.
        import ipaddress
        sources = " or ".join("src host " + str(ipaddress.IPv4Address(ip)) for ip in ips)
        expr = ("tcp src port 3000 and (" + sources + ") and "
                "tcp[((tcp[12] & 0xf0) >> 2):4] = 0x48545450 and "
                "tcp[((tcp[12] & 0xf0) >> 2)+8:4] = 0x20323030")
        with tempfile.TemporaryFile() as out, subprocess.Popen(
                ["tcpdump","-i","any","-nn","-Q","in","-l","-S","-s","96",expr],
                stdout=out, stderr=subprocess.PIPE) as proc:
            counts = {}
            try:
                time.sleep(.5)
                require(proc.poll() is None, "response monitor unavailable")
                yield counts
            finally:
                proc.send_signal(signal.SIGINT)
                proc.communicate(timeout=5)
            require(proc.returncode == 0, "response monitor failed")
            out.seek(0)
            rows = out.read().decode().splitlines()
            for ip in ips:
                # Deduplicate the same TCP segment observed on multiple interfaces.
                counts[ip] = response_count(rows, ip)

    @contextmanager
    def products(self):
        t = self.table
        self.sql(f"""BEGIN; CREATE TABLE public.{t}(sku integer PRIMARY KEY, cents integer NOT NULL);
          INSERT INTO public.{t} SELECT i,i*100 FROM generate_series(1,128) AS i;
          ALTER TABLE public.{t} ENABLE ROW LEVEL SECURITY;
          REVOKE ALL ON public.{t} FROM PUBLIC,anon,authenticated;
          GRANT SELECT ON public.{t} TO anon;
          CREATE POLICY products ON public.{t} FOR SELECT TO anon USING (true); COMMIT;""")
        try:
            reload_schema(self.primary)
            time.sleep(2)
            ip = self.primary["status"]["podIP"]
            with self.responses(ip) as counts:
                self.read()
                time.sleep(.5)
            require(counts[ip], "missing REST HTTP 200 response")
            yield
        finally:
            self.sql(f"DROP TABLE public.{t};")
            reload_schema(self.primary)


@contextmanager
def replica(pool, worker, name):
    call = pool.call
    template = deployment(pool, "rest")
    spec = template["spec"]
    require(not spec.get("initContainers") and not spec.get("hostNetwork") and
            all("secret" in v or v.get("emptyDir", {}).get("medium") == "Memory" for v in spec["volumes"]),
            "unexpected REST template")
    del spec["nodeName"]
    spec.setdefault("nodeSelector", {})["kubernetes.io/hostname"] = worker["name"]
    obj = dict(apiVersion="v1", kind="Pod", metadata=dict(name=name, namespace=pool.ns,
               labels=template["metadata"]["labels"]), spec=spec)
    uid = json.loads(call("create", "-f", "-", "-o", "json", body=json.dumps(obj).encode()))["metadata"]["uid"]
    try:
        call("wait", "--for=condition=Ready", "pod/" + name, "--timeout=100s", timeout=110)
        pod = json.loads(call("get", "pod/"+name, "-o", "json"))
        require(pod["metadata"]["uid"] == uid and pod["spec"]["nodeName"] == worker["name"],
                "unexpected replica placement")
        yield
    finally:
        opts = dict(apiVersion="v1", kind="DeleteOptions", preconditions=dict(uid=uid))
        call("delete", "--raw", f"/api/v1/namespaces/{pool.ns}/pods/{name}", "-f", "-", body=json.dumps(opts).encode())
        call("wait", "--for=delete", "pod/" + name, "--timeout=70s", timeout=80)


def advance(pool, seconds):
    deadline = time.monotonic() + seconds
    last = None
    while pool.data["pending"]:
        require(time.monotonic() < deadline, "ESS transition timed out")
        pending = pool.data["pending"]
        if pending["action"] == "joining":
            worker = pending["worker"]
            require(time.time() - worker["started"] < 210 or pool.cloud.has_pin(worker),
                    "worker identity deadline exceeded")
        phase = pool.advance(time.time())
        if phase != last:
            emit(action=phase)
            last = phase
        if pool.data["pending"]:
            time.sleep(2)


def cleanup(pool):
    pending = pool.data["pending"]
    if pending and pending["action"] == "joining":
        w = pending["worker"]
        if not w.get("ip"):
            info = pool.cloud.inspect_worker(w)
            require(info and info.get("ip"), "no verified worker address")
            w["ip"] = info["ip"]
            pool.save()
        require(w["ip"] != pool.cfg["anchor"]["ip"], "unverified worker")
        if any(n["name"] == w["name"] for n in c.nodes.discover(pool.call)):
            w["uid"] = c.nodes.verify(pool.call, w["name"], w["ip"])["uid"]
            pool.data["workers"].append(w)
            pool.start("draining", w, time.time())
        else:
            deadline = time.monotonic() + 300
            while not pool.cloud.remove_worker(w):
                pool.save()
                require(time.monotonic() < deadline, "failed bootstrap cleanup timeout")
                time.sleep(3)
            pool.data["pending"] = None
            if "heldCents" in w:
                c.ess_budget.settle(pool.data, w, pool.cfg["ecs"]["maxHourlyCents"], time.time())
            pool.event("removing-complete", w, time.time())
    if not pool.data["pending"] and pool.data["workers"]:
        w, = pool.data["workers"]
        pool.start("draining", w, time.time())
    if pool.data["pending"]:
        require(pool.data["pending"]["action"] in ("draining", "releasing", "removing"), "inspect ESS activity")
        advance(pool, 360)
    pool.cloud.check_inventory([])
    require(pool.cloud.check_group()["TotalCapacity"] == 0 and
            c.initial_policy(pool.cfg["cluster"], c.nodes.discover(pool.call))["anchor"] == pool.cfg["anchor"],
            "not back to cold start")
    emit(action="empty")


def burst_pressure(pool, primary):
    """Only the fixed one-replica acceptance layout has a known local ceiling."""
    call, anchor = pool.call, pool.cfg["anchor"]
    target = pool.app + "-rest"
    dep = json.loads(call("get", "deployment/"+target, "-o", "json"))
    meta, spec, status = dep["metadata"], dep["spec"], dep["status"]
    require(not meta.get("deletionTimestamp") and not spec.get("paused")
            and spec["replicas"] == 1 and status["observedGeneration"] == meta["generation"]
            and all(status.get(k) == 1 for k in ("availableReplicas", "readyReplicas", "updatedReplicas", "replicas"))
            and spec["template"]["spec"]["nodeName"] == anchor["name"]
            and not any(h["spec"]["scaleTargetRef"]["name"] == target
                        for h in topology._items(call, "horizontalpodautoscalers.autoscaling")),
            "expected fixed single REST; use the project controller for HPA")
    selector = f"{topology.INSTANCE}={pool.app},{topology.COMPONENT}=rest"
    pod, = topology._items(call, "pods", "-l", selector)
    require(pod["metadata"]["uid"] == primary["metadata"]["uid"]
            and pod["spec"]["nodeName"] == anchor["name"], "REST changed")
    owners = {r["metadata"]["uid"] for r in topology._items(call, "replicasets", "-l", selector)
              if not r["metadata"].get("deletionTimestamp") and capacity._owner(r, "Deployment") == meta["uid"]}
    samples = capacity._cpu_samples(call, pool.ns, selector)
    measured, times = capacity._application_cpu(pool.ns, "rest", [pod], owners, samples, datetime.now(timezone.utc))
    cpu, memory, _, stamps, _ = capacity._pressure(call, [anchor])
    if measured <= capacity.DEFAULT_CPU_PERCENT or not capacity.node_pressure(cpu, memory):
        return dict(signal="hold", reason="insufficient REST CPU or anchor pressure")
    return dict(signal="up", component="rest", sampledAt=min(times + stamps), sampleEnd=max(times + stamps))


def exercise(pool, traffic):
    for role in c.nodes.ROLES:
        deployment(pool, role, label=True)
    pump = threading.Thread(target=traffic.pump, daemon=True)
    pump.start()
    try:
        history = {}
        deadline = time.monotonic() + 60 * max(2, pool.cfg["upWindows"])
        while True:
            before = traffic.ok
            time.sleep(3)
            emit(action="demand", successes=traffic.ok-before, errors=traffic.failed)
            require(traffic.ok-before >= 30 and not traffic.failed, "insufficient verified demand")
            action, history = c.decision(burst_pressure(pool, traffic.primary), history, time.time(), pool.cfg)
            if action == "up":
                break
            require(time.monotonic() < deadline, "insufficient distinct CPU windows")
        pool.reserve(time.time())
        emit(action="reserved")
        advance(pool, 420)
        worker, = pool.data["workers"]
        name = "sbi-rest-" + worker["operation"][:16]
        with replica(pool, worker, name):
            primary = traffic.primary["status"]["podIP"]
            secondary = json.loads(pool.call("get", "pod/"+name, "-o", "json"))["status"]["podIP"]
            emit(action="ready", worker=worker["id"])
            time.sleep(3)
            with traffic.responses(primary, secondary) as counts:
                time.sleep(12)
            a, b = counts[primary], counts[secondary]
            emit(action="shared", anchor=a, worker=b, successes=traffic.ok, errors=traffic.failed)
            require(min(a,b) > 0 and not traffic.failed, "load sharing failed")
            traffic.stop.set()
            pump.join()
            before = traffic.ok
            for _ in range(pool.cfg["downWindows"]):
                with traffic.responses(primary, secondary) as low:
                    time.sleep(3)
                require(traffic.ok == before and sum(low.values()) < 6, "load still present")
            emit(action="idle")
    finally:
        traffic.stop.set()
        pump.join()
        cleanup(pool)
    traffic.read()


def main():
    parser = argparse.ArgumentParser(allow_abbrev=False)
    for key in ("namespace", "name", "host", "authorize-ecs"):
        parser.add_argument("--"+key, required=True)
    parser.add_argument("--policy", type=Path, required=True)
    parser.add_argument("--state", type=Path, required=True)
    parser.add_argument("--approve-total-cents", type=int, required=True)
    parser.add_argument("--check-only", action="store_true")
    args = parser.parse_args()
    os.umask(0o077)
    info = args.policy.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() == 0 and not info.st_mode & 0o022,
            "trusted policy required")
    if args.policy == Path("/etc/sbi/aliyun") / args.name / "ess.json":
        os.environ.update(HOME=str(args.policy.parent), PATH="/opt/sbi/bin:/usr/local/bin:/usr/bin:/bin")
    cfg = json.loads(args.policy.read_bytes(), object_pairs_hook=c.unique)
    c.validate(cfg)
    c.workloads.render(args.namespace, args.name, "unused")
    kube = "/etc/rancher/k3s/k3s.yaml"
    call = c.release.kubectl(kube, args.namespace)
    system = c.release.kubectl(kube, "kube-system")
    cloud = c.provider(cfg, signed_identity=True)
    require(cfg["join"]["knownHosts"] == "ecs-identity" and cfg["cluster"] == args.authorize_ecs ==
            json.loads(call("get","ns/kube-system","-o","json"))["metadata"]["uid"], "wrong cluster or trust")
    with c.checkpoint.locked(args.state.with_name(args.state.name+".scheduler")), c.checkpoint.locked(args.state) as journal:
        pool = c.Pool(call, journal, cfg, args.namespace, args.name, cloud)
        pool.claim(system, preview=True)
        require(c.initial_policy(cfg["cluster"], c.nodes.discover(call))["anchor"] == cfg["anchor"]
                and cloud.check_group()["MaxSize"] == 1, "expected single anchor and one worker limit")
        limit = ceiling(pool, args.approve_total_cents, time.time())
        pool.cfg = dict(cfg, maxMonthlyCents=limit)
        for role in c.nodes.ROLES:
            deployment(pool, role)
        with tempfile.TemporaryDirectory(dir=args.policy.parent) as d, short_token(Path(cfg["join"]["tokenFile"]), kube):
            pool.worker_bundle = (Path(d), ess_peak.prepare(Path(d), cfg["join"]["digest"]))
            budget = pool.budget(time.time())
            traffic = Traffic(pool, args.host)
            with traffic.products():
                emit(action="preflight", budget=budget)
                if not args.check_only:
                    pool.claim(system)
                    exercise(pool, traffic)
    emit(action="complete")


if __name__ == "__main__":
    main()

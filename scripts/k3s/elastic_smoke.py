"""Local-only application pressure to K3s worker lifecycle. Never calls ECS or SSH."""
import argparse
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compute
import p8_control as control
import p8_upgrade as lab


def exercise(root, manifest, token, start, containers, gateway, archive, report):
    count = report["workers"]
    target = 4 if count == 1 else 6
    fn = root / "functions" / "quote"
    fn.mkdir(parents=True)
    (fn/"index.ts").write_text('Deno.serve(() => new Response("v1"))')
    args = [*lab.APP, "--secret", "p8up", "--functions-dir", str(fn.parent), "--pool", "4",
            "--budget", str(10*target), "--rest-max", str(target), "--rest-rps", "2", "--functions-max", "2",
            "--functions-rps", "500", "--stabilization", "15", "--keda-manifest", str(manifest)]
    def command(*args):
        return json.loads(subprocess.check_output(["bash", str(lab.HERE.parent/"install-supabase-node.sh"),
                                                   "k3s", "elastic", *args], timeout=600))
    plan = command("plan", *args)
    print("Installing elastic workloads", flush=True)
    result = command("install", *args, "--digest", plan["digest"], "--state", str(root/"install"))
    lab.require(not result["cloud"] and result["stage"] == "enabled", "unexpected installation")
    lab.probe(token, "v1", 3)
    cfg = result["policy"]
    cfg.update(ecs=dict(maxHourlyCents=100), join={}, maxMonthlyCents=74400*count, maxNodes=count+1,
               upWindows=1, downWindows=1, cooldown=5)
    call = compute.release.kubectl("/p8up", "p8up")
    agent_token = lab.docker("exec", "p8up-k3s", "cat", "/var/lib/rancher/k3s/server/agent-token")

    class LocalWorker:
        def __init__(self):
            self.rows = {}

        def inventory(self):
            return list(self.rows.values())

        def quote(self):
            return 100

        def ensure(self, operation, name):
            lab.require(name not in self.rows and len(self.rows) < count, "duplicate worker")
            cid = start(name, "--privileged", "--tmpfs", "/run", "--tmpfs", "/var/run",
                             "--entrypoint", "/bin/sh", lab.K3S, "-ec", """
ip route add default via "$1"
until test -s /run/token; do sleep 1; done
exec /bin/k3s agent --node-name "$2" --server https://p8up-k3s:6443 --token-file /run/token "$3"
""", "boot", gateway, name, "--kubelet-arg=max-pods="+("1" if count == 2 and not self.rows else "110"))
            ip = lab.docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", cid)
            self.rows[name] = dict(id=cid, hostname=name, ip=ip, operation=operation)
            return dict(id=cid)

        def inspect(self, operation, name, cid):
            row = self.rows[name]
            lab.require((operation, cid) == (row["operation"], row["id"]), "worker changed")
            return dict(status="Running", ip=row["ip"])

        def join(self, settings, name, ip):
            cid = self.rows[name]["id"]
            lab.require(ip == self.rows[name]["ip"], "wrong worker")
            lab.docker("exec", cid, "mkdir", "-p", "/var/lib/rancher/k3s/agent/images")
            lab.docker("cp", str(archive), cid+":/var/lib/rancher/k3s/agent/images/workloads.tar")
            lab.docker("exec", "-i", cid, "sh", "-ec", "umask 077; cat >/run/key; mv /run/key /run/token",
                       data=agent_token.encode())
            control.wait(lambda: control.runtime_ready(cid))
            control.wait(lambda: any(n["name"] == name and n["schedulable"] for n in compute.nodes.discover(call)))

        def release(self, operation, name, cid, expected_ip):
            lab.require(self.inspect(operation, name, cid)["ip"] == expected_ip, "unowned release")
            lab.docker("rm", "-fv", cid)
            containers.remove(cid)
            del self.rows[name]
            return True

    cloud = LocalWorker()
    stop = threading.Event()
    errors = []
    def traffic():
        try:
            while not stop.is_set():
                lab.probe(token, "v1", 12)
                time.sleep(.2)
        except Exception as exc:
            errors.append(exc)

    thread = threading.Thread(target=traffic)
    report.update(events=[], release=result["release"], nodes=[1])
    with compute.checkpoint.locked(root/"pool") as journal, patch.object(compute, "credentials"), \
            patch.object(compute, "join_worker", cloud.join):
        pool = compute.Pool(call, journal, cfg, "p8up", "shop", cloud)
        pool.claim(compute.release.kubectl("/p8up", "kube-system"))
        thread.start()
        try:
            until = time.monotonic() + 360
            while time.monotonic() < until:
                if errors:
                    raise errors[0]
                event = pool.tick(time.time())
                print(event, flush=True)
                report["events"].append(event)
                if event["action"] in ("joining-complete", "removing-complete"):
                    live = compute.nodes.discover(call)
                    lab.require({n["name"] for n in live} == {"p8up-k3s", *cloud.rows}, "inventory mismatch")
                    report["nodes"].append(len(live))
                    # Reconstruct the controller from its durable state after each transition.
                    pool = compute.Pool(call, journal, cfg, "p8up", "shop", cloud)
                if len(cloud.rows) == count and event.get("ready", 0) >= target+1 and not stop.is_set():
                    for name in cloud.rows:
                        pods = json.loads(lab.kubectl("get", "pods", "--field-selector", "spec.nodeName="+name,
                                                      "-o", "json"))["items"]
                        pod = next(p for p in pods if p["metadata"]["name"].startswith("shop-rest-"))
                        body = lab.docker("exec", "-i", "p8up-k3s", "sh", "-ec",
                            'read -r key; wget -qO- --header="Authorization: Bearer $key" "$1"',
                            "probe", "http://"+pod["status"]["podIP"]+":3000/quote?id=eq.1", data=token+b"\n")
                        lab.require(json.loads(body) == [{"id":1, "total":3897}], "worker query failed")
                    report.update(workerQueryVerified=True, verifiedWorkers=count)
                    stop.set()
                    thread.join()
                if event["action"] == "removing-complete":
                    lab.probe(token, "v1", 3)
                    if not cloud.rows:
                        expected = [1, 2, 1] if count == 1 else [1, 2, 3, 2, 1]
                        lab.require(not errors and report.get("workerQueryVerified") and report["nodes"] == expected
                                    and pool.data["reserved"] == 74400*count and not pool.data["workers"]
                                    and not pool.data["pending"], "invalid final topology or ledger")
                        report.update(finalProbe=True, reservedCents=pool.data["reserved"], status="passed")
                        return
                time.sleep(5)
            raise RuntimeError("worker lifecycle timed out")
        finally:
            stop.set()
            thread.join()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--keda-manifest", type=Path, required=True)
    parser.add_argument("--keda-archive", type=Path, required=True)
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--workers", type=int, choices=(1, 2), default=1)
    a = parser.parse_args()
    report = dict(workers=a.workers, scope="docker-k3s-simulated-ecs", status="failed")
    with a.report.open("x") as out, tempfile.TemporaryDirectory() as temp:
        root = Path(temp)
        lab.configure(root)
        try:
            lab.exercise(root, a.keda_manifest.resolve(strict=True), report, a.keda_archive, lifecycle=exercise)
        finally:
            json.dump(report, out, indent=2)
            out.write("\n")

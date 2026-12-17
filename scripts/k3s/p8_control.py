"""Opt-in Docker-only K3s minor upgrade and datastore recovery."""
import argparse
from datetime import datetime
import json
from pathlib import Path
import re
import secrets
import subprocess
import tempfile
import time

OLD = "v1.34.5-k3s1"
NEW = "v1.35.2-k3s1"
BOX = "busybox:1.37.0"
BASE = "/var/lib/rancher/k3s"


def docker(*args, stdin=None, timeout=150):
    return subprocess.run(["docker", *args], stdin=stdin, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, check=True, timeout=timeout).stdout.decode().strip()


def wait(check, seconds=150):
    end = time.monotonic() + seconds
    while True:
        try:
            if check():
                return
        except subprocess.CalledProcessError as exc:
            if exc.returncode == 137:
                raise
        if time.monotonic() >= end:
            raise RuntimeError("K3s readiness timeout")
        time.sleep(2)


def runtime_ready(cid):
    if not state(cid)["Running"]:
        raise RuntimeError("server stopped during boot")
    # docker exec joins the container root cgroup. Do not race K3s moving PID 1
    # into /init and enabling cgroup v2 subtree controllers (EBUSY).
    logs = subprocess.run(["docker", "logs", cid], stdout=subprocess.PIPE,
                          stderr=subprocess.STDOUT, check=True, timeout=10).stdout
    if b"failed to enable controller" in logs:
        raise RuntimeError("K3s cgroup controller initialization failed")
    return b"containerd is now running" in logs


def fresh_lease(renewed, started):
    def utc(value):
        # Docker emits nanoseconds, Python 3.9 accepts at most microseconds.
        value = re.sub(r"\.(\d+)Z$", lambda m: "." + m[1][:6].ljust(6, "0") + "Z", value)
        return datetime.fromisoformat(value.replace("Z", "+00:00"))
    return bool(renewed) and utc(renewed) > utc(started)


def state(cid):
    return json.loads(docker("inspect", "-f", "{{json .State}}", cid))


def drill(size, archive, *, membership=None, enroll=None):
    prefix = "p8cp-" + secrets.token_hex(5)
    nodes = [prefix + "-" + str(i) for i in range(size)]
    first = nodes[0]
    volumes, running, ips = [], {}, {}
    stages = []
    network = docker("network", "create", "--internal", prefix)

    def volume(name):
        volumes.append(docker("volume", "create", name))
        return volumes[-1]

    def stop(n):
        docker("stop", "-t", "20", running[n])
        stopped = state(running[n])
        if stopped["Running"] or stopped["OOMKilled"] or stopped["ExitCode"] not in (0, 143):
            raise RuntimeError("unclean K3s stop, refusing to reuse state")
        docker("rm", "-v", running[n])
        del running[n]

    def kub(*args, node=first):
        return docker("exec", running[node], "kubectl", "--request-timeout=10s", *args)

    def start(n, version, reset=None):
        print(prefix, n, version, "restore" if reset else "start", flush=True)
        opts = ["--disable=traefik,servicelb,metrics-server,local-storage,coredns",
                "--disable-network-policy", "--node-name", n, "--token-file", "/key/token"]
        if size > 1:
            if reset:
                opts += ["--cluster-reset", "--cluster-reset-restore-path", reset]
            elif n == first:
                opts += ["--cluster-init"]
            else:
                opts += ["--server", "https://" + ips[first] + ":6443"]
        cid = docker("run", "-d", "--pull=never", "--privileged", "--network", prefix,
                     *(["--ip", ips[n]] if n in ips else []), "--name", n, "--hostname", n,
                     "--tmpfs", "/run", "--tmpfs", "/var/run", "-v", data[n]+":"+BASE,
                     "-v", n+"-identity:/etc/rancher/node", "-v", key+":/key:ro",
                     "--entrypoint", "/bin/sh", "rancher/k3s:"+version, "-ec",
                     'ip route add default via "$1"; shift; exec /bin/k3s server "$@"',
                     "boot", gateway, *opts)
        running[n] = cid
        ips[n] = docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", cid)
        if reset:
            if docker("wait", cid) != "0":
                raise RuntimeError("etcd reset failed")
            stop(n)
            return
        wait(lambda: runtime_ready(cid))
        docker("exec", cid, "sh", "-ec",
               'test -S /run/k3s/containerd/containerd.sock; '
               'if test -f /sys/fs/cgroup/cgroup.controllers; then '
               'for c in cpu cpuset memory pids; do grep -qw "$c" /sys/fs/cgroup/cgroup.subtree_control; done; fi')
        with archive.open("rb") as f:
            docker("exec", "-i", cid, "ctr", "images", "import", "-", stdin=f)
        boot = state(cid)["StartedAt"]
        def ready():
            current = state(cid)
            if not current["Running"] or current["OOMKilled"] or current["StartedAt"] != boot:
                raise RuntimeError("K3s server interrupted during boot")
            # Restored Node status can still report Ready for the previous kubelet.
            return (kub("get", "--raw=/readyz", node=n) == "ok"
                    and fresh_lease(kub("get", "lease", n, "-n", "kube-node-lease", "-o",
                                        "jsonpath={.spec.renewTime}", node=n), boot)
                    and kub("get", "node", n, "-o", "jsonpath={.status.nodeInfo.kubeletVersion}", node=n)
                    == version.replace("-k3s", "+k3s"))
        wait(ready)
        kub("wait", "node/"+n, "--for=condition=Ready", "--timeout=90s", node=n)

    def verify(stage, version, marker, started):
        for n in nodes:
            actual = json.loads(kub("get", "--raw=/version", node=n))["gitVersion"]
            if actual != version.replace("-k3s", "+k3s") or kub("get", "--raw=/readyz", node=n) != "ok":
                raise RuntimeError("server version or health mismatch")
        kub("wait", "nodes", "--all", "--for=condition=Ready", "--timeout=90s")
        if kub("get", "cm", "checkpoint", "-o", "jsonpath={.data.value}") != marker:
            raise RuntimeError("checkpoint mismatch")
        kub("rollout", "restart", "deployment/shop")
        kub("rollout", "status", "deployment/shop", "--timeout=120s")
        wait(lambda: kub("exec", "deployment/shop", "--", "wget", "-qO-", "http://127.0.0.1:8080") == "ok")
        kub("create", "cm", "write-"+stage, "--from-literal=status=ok")
        if stage == "rollback" and kub("get", "cm", "write-upgrade", "--ignore-not-found", "-o", "name"):
            raise RuntimeError("post-snapshot write still present")
        stages.append(dict(stage=stage, version=actual, ready=size, checkpoint=marker,
                           http=True, writable=True, fresh_lease=True, elapsed_s=round(time.monotonic()-started, 2)))
        print(stages[-1], flush=True)

    try:
        gateway = docker("network", "inspect", "-f", "{{(index .IPAM.Config 0).Gateway}}", network)
        key = volume(prefix+"-key")
        docker("run", "--rm", "--network=none", "-v", key+":/key", BOX, "sh", "-ec",
               "umask 077; head -c 32 /dev/urandom | base64 > /key/token")
        data = {n: volume(n+"-data") for n in nodes}
        t = time.monotonic()
        if enroll:
            volume(first+"-identity")
            start(first, OLD)
            def join(name, ip):
                ips[name] = ip
                data[name] = volume(name+"-data")
                volume(name+"-identity")
                start(name, OLD)
            enroll(kub, join, gateway)
            return
        for n in nodes:
            volume(n+"-identity")
            start(n, OLD)
            if membership:
                membership(kub, len(running))
        if membership:
            return
        kub("create", "cm", "checkpoint", "--from-literal=value=before")
        kub("create", "deployment", "shop", "--image="+BOX, "--", "sh", "-ec",
            "echo ok >/tmp/index.html; exec httpd -f -p 8080 -h /tmp")
        verify("baseline", OLD, "before", t)
        if size > 1:
            docker("exec", running[first], "k3s", "etcd-snapshot", "save", "--name", "p8")
            snapshot = docker("exec", running[first], "sh", "-ec",
                              "ls "+BASE+"/server/db/snapshots/p8-*")
        else:
            stop(first)
            backup = volume(prefix+"-backup")
            def copy(src, dst):
                docker("run", "--rm", "--network=none", "-v", src+":/src:ro", "-v", dst+":/dst",
                       BOX, "cp", "-a", "/src/server", "/dst/")
            copy(data[first], backup)
        t = time.monotonic()
        for n in nodes:
            if n in running:
                stop(n)
            start(n, NEW)
        verify("upgrade", NEW, "before", t)
        kub("patch", "cm", "checkpoint", "--type=merge", "-p", '{"data":{"value":"after"}}')
        if kub("get", "cm", "checkpoint", "-o", "jsonpath={.data.value}") != "after":
            raise RuntimeError("new state missing")
        t = time.monotonic()
        for n in reversed(nodes):
            stop(n)
        if size > 1:
            start(first, OLD, snapshot)
            for n in nodes[1:]:
                data[n] = volume(n+"-fresh")
        else:
            data[first] = volume(first+"-fresh")
            copy(backup, data[first])
        for n in nodes:
            start(n, OLD)
        verify("rollback", OLD, "before", t)
    except Exception:
        for cid in running.values():
            info = state(cid)
            print({k: info[k] for k in ("Status", "StartedAt", "FinishedAt", "ExitCode", "OOMKilled")})
            logs = subprocess.run(["docker", "logs", "--tail", "20", cid], stdout=subprocess.PIPE,
                                  stderr=subprocess.STDOUT).stdout.decode()
            for line in logs.splitlines():
                if any(word in line.lower() for word in ("fatal", "panic", "failed")) and "token" not in line.lower():
                    print(line[:240])
        raise
    finally:
        for cid in running.values():
            docker("rm", "-f", "-v", cid)
        for v in volumes:
            docker("volume", "rm", v)
        docker("network", "rm", network)
    return dict(stages=stages, post_snapshot_write_absent=True, cleanup=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--sqlite-rounds", type=int, default=0, help="only run N independent SQLite cycles")
    parser.add_argument("--report", type=Path, required=True)
    args = parser.parse_args()
    if args.sqlite_rounds < 0:
        parser.error("negative round count")
    if args.report.exists():
        parser.error("new report required")
    with tempfile.TemporaryDirectory() as root:
        archive = Path(root)/"images.tar"
        docker("save", "-o", str(archive), BOX, "rancher/mirrored-pause:3.6")
        if args.sqlite_rounds:
            result = dict(rounds=[drill(1, archive) for _ in range(args.sqlite_rounds)])
        else:
            result = dict(sqlite=drill(1, archive), etcd=drill(3, archive))
    with args.report.open("x") as f:
        json.dump(dict(result, status="passed", cleanup=True, scope="single-host-docker"), f, indent=2)
        f.write("\n")

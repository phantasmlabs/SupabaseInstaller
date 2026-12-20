"""Run the existing V3 installation on a bootstrapped Aliyun anchor."""
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import subprocess
import sys
import tempfile
import time

if __name__ == "__main__":
    sys.path.insert(0, str(Path(__file__).resolve().parent))

import checkpoint
import compute_nodes
from ecs import require
import release
import v3_profile

ROOT = Path("/opt/sbi/scripts/k3s")
CONFIG = Path("/etc/sbi/aliyun")
STATES = Path("/var/lib/sbi/v3")
UNITS = Path("/etc/systemd/system")
KUBE = "/etc/rancher/k3s/k3s.yaml"
PYTHON = ["/usr/bin/python3", "-I", "-B"]


def _profile(p, names, cluster):
    name, mode = p["name"], p["mode"]
    require(re.fullmatch(r"[a-z](?:[a-z0-9-]{0,18}[a-z0-9])?", name)
            and re.fullmatch(r"[A-Za-z0-9-]{1,64}", cluster), "invalid project or cluster")
    require(mode in ("single", "ha", "elastic"), "unexpected profile mode")
    fields = ["data-a", "data-b", "data-c", "app-a", "read-a"]
    require(set(names) == set(fields[:{"single": 1, "ha": 4, "elastic": 5}[mode]]), "wrong host inventory")
    cfg = dict(version=1, mode=mode, name=name, namespace="sbi-" + name,
               projectOrigin=p["origin"], databaseNode=names["data-a"],
               s3Files=str(CONFIG / name / "s3"))
    if mode != "single":
        cfg.update(applicationNode=names["app-a"], replicaNodes=[names["data-b"], names["data-c"]])
    if mode == "elastic":
        cfg["readerNodes"] = [names["read-a"]]
    v3_profile._flags(cfg)
    return cfg


def script(p, names, cluster):
    """No application secrets, private keys or session credentials travel via Cloud Assistant."""
    _profile(p, names, cluster)
    args = {key: p[key] for key in ("name", "mode", "origin")}
    return ("#!/bin/bash\nset -eu\numask 077\nexport PATH=/usr/local/bin:/usr/bin:/bin\nexec " +
            shlex.join([*PYTHON, str(ROOT / "aliyun_host.py"), json.dumps([args, names, cluster])]) +
            " 2>/dev/null\n")


def _write_once(path, data):
    # Never truncate a previous deployment's config or systemd unit.
    with tempfile.NamedTemporaryFile(dir=path.parent) as tmp:
        tmp.write(data)
        tmp.flush()
        os.fsync(tmp.fileno())
        try:
            os.link(tmp.name, path)
        except FileExistsError:
            require(not path.is_symlink() and path.is_file() and path.stat().st_uid == os.geteuid()
                    and not path.stat().st_mode & 0o022 and path.read_bytes() == data, "deployment file conflict")


def _run(*args):
    return subprocess.run(args, check=True, capture_output=True, stdin=subprocess.DEVNULL,
                          timeout=1800).stdout


def _watch(name, cluster):
    unit = UNITS / ("sbi-aliyun-ha-" + name + ".service")
    source = (ROOT / "sbi-v3-ha@.service").read_text()
    old = "EnvironmentFile=/etc/sbi/v3/%i.env"
    management = " --management ${MANAGEMENT}"
    require(source.count(old) == source.count(management) == 1, "unexpected controller unit")
    data = source.replace(old, f"Environment=CLUSTER_UID={cluster} KUBECONFIG={KUBE}")
    _write_once(unit, data.replace(management, "").replace("%i", name).encode())
    _run("systemctl", "daemon-reload")
    _run("systemctl", "enable", "--now", unit.name)
    invocation = _run("systemctl", "show", unit.name, "-p", "InvocationID", "--value").decode().strip()
    require(re.fullmatch("[a-f0-9]{32}", invocation), "missing controller invocation")
    for _ in range(45):
        _run("systemctl", "is-active", "--quiet", unit.name)
        logs = _run("journalctl", "--no-pager", "-o", "cat", "-n", "3", "_SYSTEMD_INVOCATION_ID=" + invocation)
        if logs.splitlines()[-1:] == [b"watch"]:
            return
        time.sleep(1)
    raise ValueError("no healthy controller sample")


class DeploymentFailure(ValueError):
    def __init__(self, code):
        self.code = code
        super().__init__(FAILURES[code])


# Only these fixed diagnostics may cross the SSH boundary.
FAILURES = {
    71: "V3 node scheduling or network readiness failed.",
    72: "V3 plan failed before workload creation.",
    73: "V3 workload installation failed. Check project events.",
    74: "PostgreSQL signal probe failed. Check K3s AppArmor runtime mapping.",
}


def _wait_nodes(call, names, timeout=120):
    # Kubelet Ready can precede both CIDR allocation and taint removal.
    deadline = time.monotonic() + timeout
    pinned = {}
    while True:
        nodes = {node["name"]: (node, obj) for node, obj in compute_nodes._inventory(call)}
        pending = False
        for name in names.values():
            if name not in nodes:
                require(name not in pinned, "deployment node disappeared")
                pending = True
                continue
            node, obj = nodes[name]
            require(node["uid"] and pinned.setdefault(name, node["uid"]) == node["uid"]
                    and not node["cordoned"] and not obj["metadata"].get("deletionTimestamp"),
                    "deployment node replaced, deleting or cordoned")
            if not (node["schedulable"] and node["ip"] and obj.get("spec", {}).get("podCIDR")):
                pending = True
        if not pending:
            return
        if time.monotonic() >= deadline:
            raise DeploymentFailure(71)
        time.sleep(1)


def install(p, names, cluster):
    cfg = _profile(p, names, cluster)
    name, ns = cfg["name"], cfg["namespace"]
    home, state = CONFIG / name, STATES / name
    require(home.resolve(strict=True) == home and home.stat().st_uid == os.geteuid()
            and not home.stat().st_mode & 0o022, "unsafe project directory")
    call = release.kubectl(KUBE, ns)
    require(json.loads(call("get", "namespace/kube-system", "-o", "json"))["metadata"]["uid"] == cluster,
            "wrong K3s cluster")
    STATES.mkdir(parents=True, exist_ok=True, mode=0o700)
    require(STATES.resolve() == STATES and STATES.stat().st_uid == os.geteuid()
            and not STATES.stat().st_mode & 0o022, "unsafe state directory")
    with checkpoint.locked(home / "bootstrap") as journal:
        record = journal.read()
        identity = dict(cluster=cluster, profile=cfg)
        existing = call("get", "namespace/" + ns, "--ignore-not-found", "-o", "json")
        if not record:
            require(not existing and not state.exists(), "unmanaged namespace or state")
            record = dict(identity=identity, operation=secrets.token_hex(16))
            journal.write(record)
        require(record["identity"] == identity, "deployment changed")
        owner = {"sbi-aliyun-owner": record["operation"]}
        if not existing:
            require("uid" not in record and not state.exists(), "namespace lost")
            spec = dict(apiVersion="v1", kind="Namespace", metadata=dict(name=ns, labels=owner))
            existing = call("create", "-f", "-", "-o", "json", body=json.dumps(spec).encode())
        meta = json.loads(existing)["metadata"]
        require(meta["name"] == ns and not meta.get("deletionTimestamp") and
                owner.items() <= meta.get("labels", {}).items() and meta["uid"] and
                record.setdefault("uid", meta["uid"]) == meta["uid"], "foreign namespace")
        journal.write(record)
        profile = home / "v3.json"
        _write_once(profile, json.dumps(cfg, sort_keys=True).encode())
        args = ["--profile", str(profile), "--authorize-cluster", cluster, "--kubeconfig", KUBE]
        command = [*PYTHON, str(ROOT / "v3.py")]
        current = checkpoint.snapshot(state) if state.exists() else None
        if not current or not current.get("installed"):
            require("v3Operation" not in record, "installed state missing")
            _wait_nodes(call, names)
            try:
                _run(*command, "plan", *args)
            except subprocess.SubprocessError:
                raise DeploymentFailure(72) from None
            try:
                _run(*command, "install", *args, "--state", str(state))
            except subprocess.SubprocessError:
                code = 73
                try:
                    failed = checkpoint.snapshot(state)
                    op = failed["operation"]
                    if re.fullmatch("[a-f0-9]{32}", op) and failed["identity"]["namespaceUID"] == meta["uid"]:
                        pods = json.loads(call("get", "pods", "-l", "sbi-v3-database="+op, "-o", "json"))
                        if any(c.get("name") == "postgres" and
                               c.get(key, {}).get("terminated", {}).get("exitCode") == 74
                               for pod in pods["items"] for c in pod.get("status", {}).get("containerStatuses", [])
                               for key in ("state", "lastState")):
                            code = 74
                except (OSError, KeyError, ValueError, TypeError, subprocess.SubprocessError):
                    pass  # Keep the original sanitized error if the API is offline.
                raise DeploymentFailure(code) from None
            current = checkpoint.snapshot(state)
        require(current and current.get("installed") and current["name"] == name and current["namespace"] == ns
                and current["identity"]["cluster"] == cluster and current["identity"]["namespaceUID"] == meta["uid"]
                and record.setdefault("v3Operation", current["operation"]) == current["operation"],
                "incomplete or replaced V3 deployment")
        journal.write(record)
        if p["mode"] != "single":
            _watch(name, cluster)
    return "installed"


if __name__ == "__main__":
    require(os.geteuid() == 0, "root required")
    try:
        print(install(*json.loads(sys.argv[1])))
    except DeploymentFailure as exc:
        sys.exit(exc.code)

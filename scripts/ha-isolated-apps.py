#!/usr/bin/env python3
"""Run a private application drill on a restored, disposable local recovery point."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import sys

region = runpy.run_path(str(Path(__file__).with_name("ha-region.py")))
require = region["require"]
LABEL = "io.supabase-installer.drill"
SERVICES = {"rest", "auth", "storage", "functions", "realtime", "supavisor", "gateway"}
MOUNTS = {"storage": ("storage", "/var/lib/storage"), "functions": ("functions", "/home/deno/functions")}


def unique(pairs):
    require(len(dict(pairs)) == len(pairs))
    return dict(pairs)


def plan(raw, status, cid):
    cfg = json.loads(raw, object_pairs_hook=unique)
    backup = status["backup"]
    require(set(cfg) == {"projectId", "backupId", "revision", "services"} and
            all(cfg[key] == backup[key] for key in ("projectId", "backupId", "revision"))
            and type(cfg["revision"]) is int and backup["scope"] == "local")
    services = cfg["services"]
    require(isinstance(services, dict) and {"rest", "gateway"} <= set(services) <= SERVICES)
    require(re.fullmatch("[a-f0-9]{64}", cid) and re.fullmatch("[a-f0-9]{32}", status["recoveryId"]))
    for name, spec in services.items():
        require(set(spec) <= {"image", "environment", "healthcheck", "command", "entrypoint", "user"})
        require(re.fullmatch("sha256:[0-9a-f]{64}", spec["image"]))
        check = spec["healthcheck"]
        require(set(check) == {"test"} and isinstance(check["test"], list) and len(check["test"]) > 1
                and check["test"][0] in ("CMD", "CMD-SHELL") and all(isinstance(i, str) for i in check["test"]))
        require(isinstance(spec["environment"], dict) and all(re.fullmatch("[A-Za-z_][A-Za-z0-9_]*", k)
                and isinstance(v, str) for k, v in spec["environment"].items()))
        for field in ("command", "entrypoint"):
            if field in spec:
                require(isinstance(spec[field], list) and all(isinstance(v, str) for v in spec[field]))
        if "user" in spec:
            require(isinstance(spec["user"], str))
        if name in MOUNTS:
            path, mount = MOUNTS[name]
            source = Path(status["target"]) / "project/volumes" / path
            require(source.is_dir() and source.resolve(strict=True) == source)
            spec["volumes"] = [dict(type="bind", source=str(source), target=mount, read_only=True,
                                    bind={"create_host_path": False})]
        if name == "storage":
            require(spec["environment"].get("STORAGE_BACKEND") == "file")
        check.update(interval="5s", timeout="4s", retries=18)
        spec.update(network_mode="container:" + cid, restart="no", cap_drop=["ALL"],
                    security_opt=["no-new-privileges:true"], logging={"driver": "none"},
                    labels={LABEL: status["recoveryId"]})
    return json.dumps({"services": services}, allow_nan=False).replace("$", "$$").encode()


def drill(a, run=region["run"]):
    raw = region["read"](a.release, 1 << 20, True)
    require(hashlib.sha256(raw).hexdigest() == a.sha256)
    env = dict(region["ENV"], DATABASE_BACKUP_KEY_FILE=str(a.key_file))

    def db(action):
        return json.loads(run([str(a.provisioner), "recovery-db", "--action", action,
                               "--target", str(a.target)], env))

    status = db("verify")
    rid = status["recoveryId"]
    require(status["state"] == "stopped" and status["target"] == str(a.target)
            and status["format"] == "isolated-postgres17-v1" and status["container"] == "sbi-recovery-" + rid)
    body = plan(raw, status, "0" * 64)
    services = json.loads(body)["services"]
    for spec in services.values():
        image = spec["image"]
        require(run(["docker", "image", "inspect", "--format", "{{.Id}}", image]).decode().strip() == image)
    project = "sbi-drill-" + rid
    prefix = ["docker", "compose", "--env-file", "/dev/null", "--project-name", project, "--file", "-"]
    require(not run(["docker", "ps", "-aq", "--filter", "label=com.docker.compose.project=" + project]).strip(),
            "previous drill containers still present")
    active = db("start-drill")
    require(active["recoveryId"] == rid and active["state"] == "running"
            and active["container"] == status["container"])
    try:
        row, = json.loads(run(["docker", "inspect", "--type", "container", active["container"]]))
        require(row["HostConfig"]["NetworkMode"] == "none" and not row["HostConfig"]["PortBindings"]
                and row["Config"]["Labels"]["io.supabase-installer.recovery"] == rid
                and row["Image"] == status["backup"]["imageId"])
        body = plan(raw, status, row["Id"])
        try:
            run(prefix + ["up", "-d", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "150"],
                stdin=body)
            require(db("status") == active)
        finally:
            run(prefix + ["down", "--timeout", "20", "--volumes"], stdin=body)
    finally:
        require(db("stop")["state"] == "stopped")
    return {"recoveryId": rid, "services": sorted(services), "releaseSHA256": a.sha256, "state": "stopped"}


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for flag in ("provisioner", "target", "key-file", "release"):
        parser.add_argument("--" + flag, type=Path, required=True)
    parser.add_argument("--sha256", required=True)
    args = parser.parse_args()
    try:
        require(args.provisioner.is_absolute() and args.key_file.is_absolute())
        print(json.dumps(drill(args)))
    except (OSError, KeyError, TypeError, ValueError):
        sys.exit("Drill not confirmed. Check isolated containers and database state before retrying.")

"""Prepare the instance-role CLI and a disabled-by-default single-anchor policy."""
import json
import os
from pathlib import Path
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import aliyun_host as host
import compute
from ecs import require


def policy(inputs, inventory):
    name, cluster = inputs["name"], inputs["cluster"]
    home = host.CONFIG / name
    cfg = compute.initial_policy(cluster, inventory)
    require(cfg["anchor"]["ip"] == inputs["anchorIp"], "wrong primary IP")
    spec = inputs["ecs"]
    cfg.update(maxNodes=1+inputs["maxWorkers"], proactive=True, upWindows=2, downWindows=3, cooldown=15,
               maxMonthlyCents=744*spec["maxHourlyCents"]*inputs["maxWorkers"], ecs=spec, ess=inputs["ess"],
               join=dict(identityFile=str(home/"worker"), knownHosts="ecs-identity",
                         server="https://"+inputs["anchorIp"]+":6443", tokenFile=str(home/"token"),
                         digest=inputs["digest"]))
    compute.validate(cfg)
    return cfg


def prepare(inputs):
    name = inputs["name"]
    home = host.CONFIG / name
    require(home.parent == host.CONFIG and home.resolve(strict=True) == home and
            home.stat().st_uid == 0 and not home.stat().st_mode & 0o077, "invalid controller directory")
    spec = inputs["ecs"]
    call = host.release.kubectl(host.KUBE, "sbi-"+name)
    require(json.loads(call("get", "ns/kube-system", "-o", "json"))["metadata"]["uid"] == inputs["cluster"],
            "unexpected target cluster")
    os.environ.update(HOME=str(home), PATH="/opt/sbi/bin:/usr/local/bin:/usr/bin:/bin")
    subprocess.run(["/opt/sbi/bin/aliyun", "configure", "set", "--profile", spec["profile"],
                    "--mode", "EcsRamRole", "--ram-role-name", inputs["role"], "--region", spec["region"]],
                   check=True, capture_output=True, timeout=30)
    if inputs["ess"] == {}:
        require(inputs["mode"] == "single", "unbound ESS needs a single anchor")
        cfg = policy(inputs, compute.nodes.discover(call))
        host._write_once(home/"ess.json", json.dumps(cfg, sort_keys=True).encode())
        return
    cloud = compute.ess.ESS(spec, inputs["cluster"], inputs["ess"])
    cloud.identity_anchor = inputs["anchorIp"]
    for attempt in range(6):
        try:
            cloud.check_inventory([])
            require(cloud.check_group()["MaxSize"] == inputs["maxWorkers"]
                    and cloud.preflight() <= spec["maxHourlyCents"], "ESS capacity or price changed")
            break
        except ValueError:
            if attempt == 5:
                raise
            time.sleep(5)
    if inputs["mode"] == "single":
        cfg = policy(inputs, compute.nodes.discover(call))
        host._write_once(home/"ess.json", json.dumps(cfg, sort_keys=True).encode())
    else:
        host._write_once(home/"ess-inventory.json", json.dumps(inputs, sort_keys=True).encode())


if __name__ == "__main__":
    os.umask(0o077)
    prepare(json.loads(sys.argv[1]))
    print("verified")

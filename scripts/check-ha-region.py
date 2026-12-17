#!/usr/bin/python3 -IB
"""Read-only, local delivery checks. Never invoke adapters, subprocesses or services."""
import argparse
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import ssl
import stat
import sys
from types import SimpleNamespace
from urllib.parse import urlsplit

sys.dont_write_bytecode = True
BASE = Path(__file__).resolve().parent


def load(name):
    spec = importlib.util.spec_from_file_location(name, BASE / (name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def require(ok):
    if not ok:
        raise ValueError("invalid local configuration")


def dependencies(role, cfg):
    commands = []
    if role == "site":
        commands.extend(["/usr/bin/systemctl", "/usr/bin/systemd-run", "/usr/sbin/nginx", "/usr/bin/ssh"])
    if role == "guard":
        require(importlib.util.find_spec("boto3") and importlib.util.find_spec("botocore"))
        plugins = [Path.home() / ".docker/cli-plugins"]
        plugins.extend(Path(base) / "docker/cli-plugins" for base in
                       ("/usr/local/lib", "/usr/local/libexec", "/usr/lib", "/usr/libexec"))
        require(any(shutil.which(str(d / "docker-compose")) for d in plugins))
    if role in ("site", "guard"):
        commands.append("docker")
    if role == "witness" and "proofSSH" in cfg:
        commands.append("/usr/bin/ssh")
    for name in commands:
        require(shutil.which(name, path="/usr/local/bin:/usr/bin:/bin"))


def enrollment(cfg):
    require(cfg["controller"] != cfg["witness"] and
            all(re.fullmatch("[A-Za-z0-9_-]{1,128}", cfg[k]) for k in ("controller", "witness"))
            and re.fullmatch("[1-9][0-9]{0,19}", cfg["clusterId"])
            and re.fullmatch("[a-f0-9]{64}", cfg["rebuildSHA256"]))


def lease(ctrl, cfg):
    address = urlsplit(cfg["endpoint"])
    require(address.hostname and "@" not in address.netloc and address.port != 0
            and cfg["endpoint"] == "https://" + address.netloc)
    for name in ("ca", "cert", "key"):
        require(ctrl.read(cfg[name], name == "key"))
    ctx = ssl.create_default_context(cafile=cfg["ca"])
    ctx.load_cert_chain(cfg["cert"], cfg["key"], password=lambda: b"")


def witness(ctrl, cfg, path):
    e = cfg["enrollment"]
    enrollment(e)
    require(set(e) == {"controller", "witness", "clusterId", "projectId", "systemId",
                       "manifestSHA256", "rebuildSHA256"} and cfg["clusterId"] == e["clusterId"]
            and re.fullmatch("[A-Za-z0-9_-]{1,128}", e["projectId"])
            and re.fullmatch("[1-9][0-9]{0,19}", e["systemId"])
            and re.fullmatch("[a-f0-9]{64}", e["manifestSHA256"]))
    if "proofSSH" in cfg:
        require("proof" not in cfg and "proofSHA256" not in cfg)
        ctrl.ssh_command(cfg["proofSSH"])
    else:
        require(ctrl.digest(ctrl.read(cfg["proof"])) == cfg["proofSHA256"] and os.access(cfg["proof"], os.X_OK))
    lease(ctrl, cfg)


def site(ctrl, cfg, path):
    adapter = load("ha-site")
    adapter.safe(path)
    directory = Path(cfg["authority"])
    st = directory.lstat()
    require(directory.resolve(strict=True) == directory and stat.S_ISDIR(st.st_mode)
            and st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700
            and not os.path.lexists(directory / "authority.json"))
    plan = ctrl.parse(ctrl.read(cfg["planFile"]))
    require(plan["direction"] == "region")
    opts = SimpleNamespace(plan=Path(cfg["planFile"]), confirm=plan["projectId"], adapter=BASE / "ha-site.py")
    plan, identity, pins = load("ha-cutover").prepare(opts)
    req = dict(identity, action="fence", attempt="0"*32, nonce="1"*32, plan=pins["config"],
               clone=plan["recovery"], manifest=plan["manifestSHA256"], fence=None, seal=None)
    local = adapter.Site(cfg, req, directory)
    if "guard" in cfg:
        require(os.access(cfg["guard"], os.X_OK))
    require(adapter.safe(cfg["include"]) == adapter.snippet(cfg, "closed")[0])
    adapter.snippet(cfg, "target")
    enrollment(local.enrollment)
    ctrl.ssh_command(local.enrollment)
    for key, script in (("control", "ha-region-control.py"), ("rebuild", "ha-rebuild.py")):
        require(Path(cfg[key]) == BASE / script)
    rebuild = load("ha-rebuild")
    args = SimpleNamespace(action="inspect", config=Path(cfg["rebuildConfig"]), recovery=Path(req["clone"]),
                           attempt=req["attempt"], fence="offline", manifest_sha256=req["manifest"])
    db, _ = rebuild.settings(args)
    require(db["pgsodiumSHA256"] == plan["pgsodiumSHA256"] and type(db.get("autoFailover", False)) is bool)
    rebuild.material(db)


def guard(ctrl, cfg, path):
    g = load("ha-guard")
    g.private(g.CONFIG, True)
    g.private(g.STATE, True)
    ident = cfg["identity"]
    require(all(k in ident for k in g.IDENTITY) and ident["direction"] == "region"
            and path == g.CONFIG / (ident["plan"] + ".json") and cfg == g.parse(g.read(path)))
    enrollment(cfg["control"])
    lease(ctrl, cfg["lease"])
    ids = cfg["sourceInstances"]
    require(ids and len(ids) == len(set(ids)) and all(re.fullmatch("i-[a-f0-9]{17}", i) for i in ids))
    require(re.fullmatch("[0-9]{12}", cfg["account"]) and cfg["awsRegion"]
            and cfg["sourceUserId"] and cfg["targetUserId"] and cfg["sourceUserId"] != cfg["targetUserId"])
    _, app, _, _ = g.local_bindings(cfg, ident)
    apps = load("ha-region-apps")
    apps.safe(Path(app["state"]), True)
    apps.release(app, dict(ident, attempt="0"*32, challenge="1"*32, fence="offline"))


def main(argv=None):
    roles = {"site": site, "guard": guard, "witness": witness}
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("role", choices=roles)
    parser.add_argument("--config", required=True, type=Path)
    args = parser.parse_args(argv)
    stage = "config"
    try:
        ctrl = load("ha-region-control")
        cfg = ctrl.parse(ctrl.read(args.config, True))
        stage = "bindings"
        roles[args.role](ctrl, cfg, args.config)
        stage = "dependencies"
        dependencies(args.role, cfg)
    except Exception:
        print(json.dumps(dict(role=args.role, status="blocked", stage=stage)))
        return 1
    print(json.dumps(dict(role=args.role, status="offline-ready")))
    return 0


if __name__ == "__main__":
    sys.exit(main())

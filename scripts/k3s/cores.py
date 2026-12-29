"""Explicit, resumable expansion of a paused anchored pool to three K3s servers."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import secrets
import stat
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compute
from compute import require


class CoreECS(compute.ecs.ECS):
    protected = True

    def __init__(self, config, cluster, slot, run=None):
        super().__init__(config, cluster, run)
        require(slot in (0, 1), "unknown core slot")
        self.cluster_tag = "sbi-core-" + str(slot)

    def _tags(self, operation, hostname):
        super()._tags(operation, hostname)
        return {"sbi-managed-by":"k3s-core-v1", self.cluster_tag:self.cluster, "sbi-operation":operation}

    def release(self, *args, **kwargs):
        raise ValueError("core release requires separate recovery procedure")


def prepare(cfg, plan):
    require("anchor" in cfg and set(plan) == {"servers", "join", "maxMonthlyCents", "anchorZone"}
            and isinstance(plan["servers"], list) and len(plan["servers"]) == 2, "expected two core specifications")
    clouds = []
    for i, spec in enumerate(plan["servers"]):
        compute.validate(dict(cluster=cfg["cluster"], anchor=cfg["anchor"], minNodes=1, maxNodes=3,
                              workers=[], ecs=spec, join=plan["join"], maxMonthlyCents=plan["maxMonthlyCents"]))
        clouds.append(CoreECS(spec, cfg["cluster"], i))
    a, b = plan["servers"]
    require(all(a[k] == b[k] for k in ("currency", "region", "profile"))
            and isinstance(plan["anchorZone"], str) and plan["anchorZone"].startswith(a["region"]+"-")
            and len({a["zone"], b["zone"], plan["anchorZone"]}) == 3, "expected three separate zones in one region")
    require(plan["join"]["server"] == "https://"+cfg["anchor"]["ip"]+":6443", "join endpoint must be anchor")
    reserve = sum(c.cfg["maxHourlyCents"] for c in clouds)*744
    require(reserve <= plan["maxMonthlyCents"], "core budget exceeded")
    return clouds, reserve


def step(pool, plan, clouds, reserve, now):
    data, cfg = pool.data, pool.cfg
    digest = hashlib.sha256(json.dumps(plan, sort_keys=True).encode()).hexdigest()
    require(not data.get("shrinking"), "core retirement incomplete")
    build = data.get("coreBuild")
    require(not build or build["digest"] == digest, "core plan changed")
    require(not data.get("cores") or build, "existing core registration")
    require(data.get("paused") and not data["pending"] and not data["workers"] and not cfg["workers"]
            and cfg["maxNodes"] >= 3, "pause an empty pool with room for three servers")
    require(data.get("purchases", True), "purchases revoked")
    require(pool.call("get", "--raw=/readyz").strip() == b"ok", "API not ready")
    live = {n["name"]:n for n in compute.nodes.discover(pool.call)}
    members = build["members"] if build else []
    joined = [m for m in members if "uid" in m]
    pending = members[-1] if len(joined) < len(members) else None
    prior = dict(live)
    if pending and pending["name"] in live:
        require(pending.get("ip") and pending["ip"] == live[pending["name"]]["ip"], "unexpected joining server")
        del prior[pending["name"]]
    require(len(prior) == 1+len(joined), "unexpected cluster members")
    pins = [{k:m[k] for k in ("name","ip","uid")} for m in joined]
    pool.check_cores(prior, pins)
    for node in prior:
        labels = json.loads(pool.call("get", "node/"+node, "-o", "json"))["metadata"]["labels"]
        require("node-role.kubernetes.io/etcd" in labels and "node-role.kubernetes.io/control-plane" in labels,
                "expected embedded etcd server")
    for i, cloud in enumerate(clouds):
        rows = cloud.inventory()
        if i >= len(members):
            require(not rows, "unrecorded core instance")
            continue
        m = members[i]
        require(len(rows) <= 1, "ambiguous core inventory")
        if rows:
            row = rows[0]
            require((row["operation"], row["hostname"]) == (m["operation"], m["name"])
                    and row["id"] == m.get("id", row["id"]), "core identity changed")
        if "uid" in m:
            require(rows and row["ip"] == m["ip"] and row["status"] == "Running", "core unavailable")
    if len(joined) == 2:
        pool.bind_cores(pins, now)
        if not build.get("complete"):
            build["complete"] = True
            pool.event("core-enrollment-complete", cfg["anchor"], now)
        return "complete"
    compute.credentials(plan["join"])
    if not build:
        for cloud in clouds:
            cloud.verify_image()
            cloud.quote()
        build = dict(digest=digest, members=members, reservedCents=reserve, currency=clouds[0].cfg["currency"])
        data["coreBuild"] = build
        data["revision"] = data.get("revision", 0)+1
    cloud = clouds[len(joined)]
    if not pending:
        op = secrets.token_hex(16)
        pending = dict(operation=op, name="sbi-"+op[:16], started=now)
        members.append(pending)
        pool.event("core-reserved", pending, now)
        return "reserved"
    name, op = pending["name"], pending["operation"]
    if "id" not in pending:
        rows = cloud.inventory()
        if rows:
            require(len(rows) == 1 and (rows[0]["operation"], rows[0]["hostname"]) == (op, name),
                    "unexpected core operation")
            found = rows[0]
        else:
            require(0 <= now-pending["started"] < 1800, "expired create attempt; reconcile inventory")
            found = cloud.ensure(op, name)
        pending["id"] = found["id"]
        pool.event("core-created", pending, now)
        return "created"
    info = cloud.inspect(op, name, pending["id"])
    require(info and info["status"] in ("Pending", "Starting", "Running"), "core missing or stopped")
    if info["status"] != "Running":
        return "starting"
    ip = info["ip"]
    require(ip and ip == pending.get("ip", ip) and all(n["ip"] != ip for n in prior.values()),
            "core address changed or reused")
    if name not in live:
        pending["ip"] = ip
        pool.save()
        try:
            compute.join_worker(plan["join"], name, ip, server=True)
        except compute.BootstrapUncertain:
            return "bootstrap-uncertain"
        return "joining"
    node = live[name]
    require(node["control"] and node["ip"] == ip, "unexpected node role or IP")
    if not node["ready"]:
        return "waiting"
    pending["uid"] = node["uid"]
    pool.event("core-joined", pending, now)
    return "joined"


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for key in ("policy", "plan", "state"):
        parser.add_argument("--"+key, required=True, type=Path)
    for key in ("namespace", "name", "kubeconfig", "authorize-cores"):
        parser.add_argument("--"+key, required=True)
    a = parser.parse_args()
    def read(path):
        info = path.lstat()
        require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and not info.st_mode & 0o022,
                "expected trusted local configuration")
        return json.loads(path.read_text(), object_pairs_hook=compute.unique)
    cfg, plan = read(a.policy), read(a.plan)
    compute.validate(cfg)
    clouds, reserve = prepare(cfg, plan)
    require(a.authorize_cores == cfg["cluster"], "explicit core authorization required")
    call = compute.release.kubectl(a.kubeconfig, a.namespace)
    system = compute.release.kubectl(a.kubeconfig, "kube-system")
    for _ in range(120):
        with compute.checkpoint.locked(a.state, blocking=True) as journal:
            require(journal.read(), "missing compute ledger")
            pool = compute.Pool(call, journal, cfg, a.namespace, a.name)
            require(json.loads(call("get", "namespace/kube-system", "-o", "json"))["metadata"]["uid"]
                    == cfg["cluster"], "wrong cluster")
            pool.claim(system)
            phase = step(pool, plan, clouds, reserve, time.time())
            print(phase, flush=True)
            if phase == "complete":
                return
        time.sleep(5)
    raise ValueError("core enrollment timed out; resume with original ledger")


if __name__ == "__main__":
    os.umask(0o077)
    try:
        main()
    except (OSError, KeyError, ValueError, TypeError) as error:
        sys.exit("core enrollment stopped: "+str(error))

"""Single cold-start acceptance run using the normal ESS pool and its journal."""
import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import time
import tempfile
import threading

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compute as c
import ess_firewall as firewall
import ess_peak
from ecs import require


def emit(**fields):
    print(json.dumps(dict(fields, at=time.time())), flush=True)


def ceiling(pool, approved, now):
    cfg, data = pool.cfg, pool.data
    require(cfg["maxNodes"] == 2 and cfg["minNodes"] == 1 and cfg["proactive"]
            and not cfg["workers"] and not data["pending"] and not data["workers"]
            and not data.get("limits") and not data.get("paused") and data.get("purchases", True),
            "expected an empty, enabled single-worker pool")
    previous = data["reserved"] if data["month"] == c.timestamp(now) else 0
    if previous:
        require(data["events"] and data["events"][-1]["action"] == "removing-complete",
                "previous reservation was not released")
    limit = previous + 744 * cfg["ecs"]["maxHourlyCents"]
    require(approved == limit, "explicit cumulative ceiling must cover exactly one reservation")
    return limit


@contextmanager
def short_token(path, kubeconfig):
    require(path.is_absolute() and path.parent.resolve() == path.parent and
            path.parent.stat().st_uid == 0 and not path.parent.stat().st_mode & 0o022,
            "unsafe token directory")
    env = dict(os.environ, KUBECONFIG=kubeconfig)
    with path.open("xb") as f:
        try:
            raw = subprocess.check_output(["k3s", "token", "create", "--ttl", "60m",
                                           "--description", "sbi-ess-cycle"], timeout=30, env=env)
            match = re.fullmatch(rb"K10[a-f0-9]{64}::([a-z0-9]{6})[.][a-z0-9]{16}\n?", raw)
            require(match, "invalid short token format")
            f.write(raw)
            f.flush()
        except BaseException:
            path.unlink()
            raise
    try:
        yield
    finally:
        subprocess.run(["k3s", "token", "delete", match[1].decode()], capture_output=True,
                       check=True, timeout=30, env=env)
        path.unlink()


def expire_untrusted(pool, cloud, now):
    """Only this empty-start cycle can prove no SSH bootstrap has ever begun."""
    pending = pool.data["pending"]
    if not cloud.identity_anchor or not pending or pending["action"] != "joining":
        return False
    w = pending["worker"]
    if not w.get("ip") or now - w["started"] < 300 or cloud.has_pin(w):
        return False
    anchor = pool.cfg["anchor"]
    require(not pool.data["workers"] and "uid" not in w and w["ip"] != anchor["ip"]
            and w["name"] == cloud.node_name(w["id"]) and w["name"] != anchor["name"]
            and c.initial_policy(pool.cfg["cluster"], c.nodes.discover(pool.call))["anchor"] == anchor,
            "cannot prove unjoined worker ownership")
    pool.refresh_peers()
    if not cloud.remove_worker(w):
        pool.save()
        return "release-untrusted"
    cloud.check_inventory([])
    require(cloud.check_group()["TotalCapacity"] == 0, "ESS capacity not empty")
    pool.data.update(pending=None, history={"lastChange": now})
    if "heldCents" in w:
        c.ess_budget.settle(pool.data, w, pool.cfg["ecs"]["maxHourlyCents"], now)
    pool.event("removing-complete", w, now)
    return "identity-timeout-released"


def run(a):
    os.umask(0o077)
    st = a.policy.lstat()
    require(os.geteuid() == st.st_uid == 0 and stat.S_ISREG(st.st_mode) and not st.st_mode & 0o022,
            "trusted policy required")
    cfg = json.loads(a.policy.read_text(), object_pairs_hook=c.unique)
    c.validate(cfg)
    c.workloads.render(a.namespace, a.name, "unused")
    cloud = c.provider(cfg, signed_identity=a.signed_identity)
    require(isinstance(cloud, c.ess.ESS) and cloud.stage_public and cfg["join"]["knownHosts"] in c.CLOUD_PINS
            and cfg["cluster"] == a.authorize_ecs, "expected explicit ESS cloud trust and cluster authorization")
    call = c.release.kubectl(a.kubeconfig, a.namespace)
    system = c.release.kubectl(a.kubeconfig, "kube-system")

    def check():
        require(json.loads(call("get", "namespace/kube-system", "-o", "json"))["metadata"]["uid"]
                == cfg["cluster"], "cluster changed")

    with c.checkpoint.locked(a.state.with_name(a.state.name+".scheduler")), c.checkpoint.locked(a.state) as journal:
        check()
        pool = c.Pool(call, journal, cfg, a.namespace, a.name, cloud)
        pool.claim(system, preview=True)
        require(c.initial_policy(cfg["cluster"], c.nodes.discover(call))["anchor"] == cfg["anchor"],
                "wrong cold-start anchor")
        limit = ceiling(pool, a.approve_total_cents, time.time())
        pool.cfg = dict(cfg, maxMonthlyCents=limit)
        pool.manage_peers = True
        fast = None
        compact = None
        with tempfile.TemporaryDirectory(dir=a.policy.parent) as cache, short_token(Path(cfg["join"]["tokenFile"]), a.kubeconfig):
            if a.fast:
                root = Path(cache)
                compact = (root, ess_peak.prepare(root, cfg["join"]["digest"]))
                pool.worker_bundle = compact
                emit(action="prepared", size=sum(f.stat().st_size for f in (root/"offline").iterdir()))
                fast = ess_peak.Detector(call, a.namespace, a.name)
            budget = pool.budget(time.time())
            firewall.install(cfg["cluster"], cfg["anchor"]["ip"])
            try:
                pool.refresh_peers()
                if a.check_only:
                    emit(action="preflight", budget=budget)
                    return
                pool.claim(system)
                if fast:
                    fast.previous = ess_peak.counters(*fast.args)
                emit(action="armed", budget=budget)
                if a.commerce_dir:
                    benchmark = subprocess.Popen(["bash", str(Path(__file__).with_name("ess-commerce-replay.sh")),
                                      str(a.commerce_dir), a.namespace, a.name, "-", str(a.results), "single"],
                                     stdout=subprocess.DEVNULL)
                if fast:
                    time.sleep(1.1)
                delay_until = 0
                spread_until = 0
                start = time.monotonic()
                while True:
                    check()
                    if not pool.data["pending"] and not pool.data["workers"] and time.monotonic()-start > 300:
                        raise ValueError("no demand within five minutes")
                    try:
                        if fast and spread_until > time.monotonic() and pool.data["workers"]:
                            worker, = pool.data["workers"]
                            if ess_peak.spread(call, a.namespace, a.name, worker, cfg["anchor"]["name"]):
                                emit(action="requested-spread")
                                spread_until = 0
                        expired = expire_untrusted(pool, cloud, time.time())
                        if expired:
                            result = dict(action=expired)
                        else:
                            result = fast.tick(pool, time.time()) if fast else pool.tick(time.time())
                        if fast and not cloud.identity_anchor and result["action"] == "provisioning" and not delay_until:
                            # Avoid querying the console before cloud-init publishes its host keys.
                            delay_until = time.monotonic() + 23
                        if fast and result["action"] == "joining-complete":
                            spread_until = time.monotonic()+18
                            if a.commerce_dir:
                                threading.Thread(target=ess_peak.record_traffic,
                                    args=(cloud, dict(pool.data["workers"][0]), cfg["join"]["identityFile"],
                                          a.results/"traffic.log"), daemon=True).start()

                    except (ValueError, subprocess.SubprocessError, OSError) as exc:
                        # Resume only persisted steps. Never submit a replacement purchase.
                        pool = c.Pool(call, journal, cfg, a.namespace, a.name, cloud)
                        pool.cfg = dict(cfg, maxMonthlyCents=limit)
                        pool.manage_peers = True
                        pool.worker_bundle = compact
                        if fast:
                            fast.streak = 0
                            spread_until = 0
                        pool.data["history"].update(signal="hold", windows=0)
                        pool.save()
                        result = dict(action="blocked", reason=str(exc) if isinstance(exc, ValueError) else type(exc).__name__)
                    emit(**result)
                    if result["action"] == "identity-timeout-released":
                        raise ValueError("identity timed out before SSH; worker released")
                    if result["action"] == "removing-complete":
                        cloud.check_inventory([])
                        require(cloud.check_group()["TotalCapacity"] == 0, "ESS capacity not empty")
                        break
                    if fast and result["action"] == "joining":
                        time.sleep(max(1, delay_until-time.monotonic()))
                    elif fast and (not pool.data["workers"] or spread_until > time.monotonic()):
                        time.sleep(1.1)
                    else:
                        time.sleep(c.poll_delay(cloud, result["action"], 10))
            finally:
                firewall.uninstall(cfg["cluster"])
    if a.commerce_dir:
        require(benchmark.poll() == 0, "benchmark did not finish cleanly")
        evidence = ess_peak.same_peak(a.results)
        emit(action="same-peak", **evidence)
        require(evidence["shared"], "no same-peak REST traffic confirmed after release")
    emit(action="cycle-complete")


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for field in ("namespace", "name", "kubeconfig", "authorize-ecs"):
        p.add_argument("--"+field, required=True)
    for field in ("policy", "state"):
        p.add_argument("--"+field, type=Path, required=True)
    p.add_argument("--approve-total-cents", type=int, required=True)
    p.add_argument("--check-only", action="store_true")
    p.add_argument("--signed-identity", action="store_true", help="require pinned ESS identity without changing the ledger policy")
    p.add_argument("--fast", action="store_true", help="early load sampling and worker-only images")
    p.add_argument("--commerce-dir", type=Path, help="trusted existing lab benchmark directory")
    p.add_argument("--results", type=Path)
    args = p.parse_args()
    if args.commerce_dir:
        require(args.fast and args.results and args.results.is_absolute() and not args.results.exists(),
                "single peak requires --fast and a new absolute results directory")
        for file in (args.commerce_dir/"run.py", args.commerce_dir/"seed.sql"):
            info = file.lstat()
            require(file.is_absolute() and file.resolve() == file and stat.S_ISREG(info.st_mode)
                    and info.st_uid == 0 and not info.st_mode & 0o022, "untrusted benchmark files")
    run(args)

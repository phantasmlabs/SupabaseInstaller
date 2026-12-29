"""P8 opt-in local release gate. No public-cloud clients or deployment commands."""
import argparse
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import time

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
PYTHON = [sys.executable, "-I", "-B"]
DISCOVER = PYTHON + ["-m", "unittest", "discover", "-s", "scripts/k3s"]
CHECKS = {
    "go": ["go", "test", "./..."],
    "vet": ["go", "vet", "./..."],
    "web-types": ["npm", "run", "lint"],
    "web": ["npm", "run", "test", "--workspace", "apps/web", "--", "--run", "--maxWorkers=2"],
    "k3s": [sys.executable, "-B", "-m", "unittest", "discover", "-s", "scripts/k3s"],
    "bootstrap-simulation": ["bash", "scripts/k3s/test-bootstrap.sh"],
    "v3-failover-simulation": DISCOVER + ["-p", "test_v3_failover.py", "-v"],
    "v3-move-simulation": DISCOVER + ["-p", "test_v3_move.py", "-v"],
    "v3-readers-simulation": DISCOVER + ["-p", "test_v3_reads.py", "-v"],
    "manager-installer": ["bash", "scripts/test-install-supabase-manager.sh"],
    "node-installer": ["bash", "scripts/test-install-supabase-node.sh"],
    "local-point": PYTHON + ["scripts/test-capture-local-point.py"],
    "worker-backup": PYTHON + ["scripts/test-migrate-ha-postgres.py"],
    "schema-rollback": PYTHON + ["scripts/test-manager-upgrade.py"],
    "budget-simulation": [sys.executable, "-B", "-m", "unittest", "discover", "-s", "scripts/k3s", "-p", "test_compute.py", "-v"],
    "ecs-simulation": [sys.executable, "-B", "-m", "unittest", "discover", "-s", "scripts/k3s", "-p", "test_ecs.py", "-v"],
}
LABS = ("manager", "upgrade", "dashboard", "fault", "restore", "load", "control")
# Only verify may read the original sealed V2 regression report. Never use
# its retired checks to satisfy a new run or seal.
ARCHIVED_CHECKS_SHA256 = "3dc5be9ae6fe8d04629c5297d6928ee71f1ff2182d9212257f7f957575d6a964"


def require(value, message):
    if not value:
        raise ValueError(message)


def save(path, data):
    with path.open("x") as f:
        json.dump(data, f, indent=2, sort_keys=True, allow_nan=False)
        f.write("\n")


def checks(folder):
    evidence = {}
    for key, cmd in CHECKS.items():
        print("Checking", key, flush=True)
        start = time.monotonic()
        run = subprocess.run(cmd, cwd=ROOT, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        if run.returncode:
            sys.stderr.buffer.write(run.stdout[-10000:])
            raise ValueError(key+" failed")
        if key.endswith("-simulation") and key != "bootstrap-simulation":
            require(b"test_" in run.stdout and b"... ok" in run.stdout and b"skipped" not in run.stdout,
                    key+" missing test cases")
        evidence[key] = dict(exit_code=0, elapsed_s=round(time.monotonic()-start, 3))
    save(folder/"p8-checks.json",dict(status="passed", checks=evidence))


def validate(kind, data, *, archived=False):
    require(data["status"] == "passed", kind+" did not pass")
    if kind=="checks":
        expected=set(CHECKS)
        if archived:
            expected=expected.difference({"v3-failover-simulation","v3-move-simulation",
                                          "v3-readers-simulation","local-point","worker-backup"}) | {"ha-guards","cache-installer"}
        require(set(data["checks"]) == expected and
                all(item["exit_code"]==0 for item in data["checks"].values()), "incomplete regression suite")
        return
    require(data["cleanup"] is True,kind+" resource cleanup unconfirmed")
    if kind == "control":
        for store, count in (("sqlite", 1), ("etcd", 3)):
            trial = data[store]
            require(trial["cleanup"] is True and trial["post_snapshot_write_absent"] is True,
                    store + " recovery point not verified")
            steps = trial["stages"]
            require([(s["stage"], s["version"]) for s in steps] == [
                ("baseline", "v1.34.5+k3s1"), ("upgrade", "v1.35.2+k3s1"),
                ("rollback", "v1.34.5+k3s1")], store + " incorrect K3s versions")
            require(all(s["ready"] == count and s["fresh_lease"] is True
                        and s["http"] is True and s["writable"] is True
                        and s["checkpoint"] == "before" and s["elapsed_s"] > 0 for s in steps),
                    store + " failed health or persistence probe")
    if kind=="load":
        require(data["duration_s"]>=120 and data["sync_checks"]>=10 and
                data["verified_orders_per_node"]==data["writes"]["transactions"]+1
                and all(data[k]["failed"]==0 and data[k]["transactions"]>=100*rate
                        for k,rate in (("writes",100),("reads",200))),"sustained database load failed")
    if kind=="upgrade":
        steps=data["steps"]
        require([s["version"] for s in steps]==["v1","v2","v1","broken","v1","v2","v1"],
                "missing application rollout")
        require(data["wrongDigestRejected"] is True and data["autoscaleReleaseFence"] is True
                and data["restTLS"] is True, "missing deployment guard")
        for i,s in enumerate(steps):
            require(s["functionHTTP"]==(503 if i==3 else 200) and s["verifiedPairs"]>=1,
                    "missing business probe")
            if i in (2,4,5,6):
                require(s["rollback"] is True and s["digest"]==steps[1 if i==5 else 0]["digest"],
                        "rollback did not recover requested digest")
        services=data["dashboard"]["services"]
        require({x["role"] for x in services}=={"rest","functions"} and
                all(x["managed"] and x["ready"]>0 and x["rps"]>0 for x in services),"missing P7 metrics")
    if kind=="dashboard":
        require(data["anonymous_denied"] is True and data["stale_recognized"] is True,
                "missing Manager access controls")
    if kind=="manager":
        stages=data["stages"]
        require([r["stage"] for r in stages]==["baseline","upgrade","rollback","reapply"],"missing Manager stages")
        a,b,c,d=[r["index_sha256"] for r in stages]
        require(a==c and b==d and a!=b,"Manager web version mismatch")
        load=stages[1]
        require(load["duration_s"]>=120 and load["requests"]>=600 and load["errors"]==0,"Manager load failed")
    if kind in ("fault","restore"):
        require(type(data["rto_ms"]) is int and data["rto_ms"]>0 and type(data["rpo_ms"]) is int
                and data["rpo_ms"]>=0, "missing recovery measurements")
    if kind=="fault":
        require(data["primary_partition"]["no_false_promotion"] is True and data["rpo_ms"]==0
                and all(data[k]["lost_acknowledged_rows"]==0 for k in ("primary_partition","primary_kill"))
                and data["final"]["verified_orders_per_node"]==data["primary_kill"]["acknowledged_rows"]+1,
                "partition or failover reconciliation failed")
    if kind=="restore":
        require(len(data["trials"])==2 and len({t["image"] for t in data["trials"]})==2,"missing restore trial")
        for t in data["trials"]:
            require(t["restored_orders"]==t["restored_stock"]==1000 and t["restored_amount"]==5005000
                    and t["source_orders"]-t["restored_orders"]==t["tail_orders_outside_export"]==1
                    and all(t[k] is True for k in ("base_corruption_rejected","wal_corruption_rejected",
                                                  "write_verified","cli_restart_rls_storage_functions")),
                    "restore verification failed")


def summary(folder, *, verify=False):
    hashes={}
    reports={}
    for key in ("checks",)+LABS:
        path=folder/("p8-"+key+".json")
        raw=path.read_bytes()
        reports[key]=json.loads(raw)
        hashes[path.name]=hashlib.sha256(raw).hexdigest()
        archived=verify and key=="checks" and hashes[path.name]==ARCHIVED_CHECKS_SHA256
        validate(key,reports[key],archived=archived)
    require(reports["upgrade"]["dashboard"]["at"]==reports["dashboard"]["source_at"] and
            reports["upgrade"]["dashboard"]["application"]==reports["dashboard"]["application"],
            "dashboard sample mismatch")
    return dict(scope="local-only", status="passed", production_approved=False, sha256=hashes,
                deferred=["independent-host-failure", "multi-host-capacity-and-soak",
                          "remote-site-recovery", "provider-billing-and-cleanup"])


def main():
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument("action",choices=("run","checks","seal","verify"))
    p.add_argument("--dir",type=Path,required=True)
    p.add_argument("--keda-manifest",type=Path)
    p.add_argument("--keda-archive",type=Path)
    p.add_argument("--baseline",default="supabase-manager:ecs-lab-20261215")
    a=p.parse_args()
    folder=a.dir.resolve()
    if a.action=="run":
        require(a.keda_manifest and a.keda_manifest.is_file(),"supply pinned offline KEDA manifest")
        require(not a.keda_archive or a.keda_archive.is_file(),"missing KEDA archive")
        folder.mkdir(mode=0o700,parents=True,exist_ok=False)
    if a.action in ("checks","run"):
        checks(folder)
        if a.action=="checks":
            return
        for key in LABS:
            cmd=PYTHON+[str(HERE/("p8_"+key+".py")), "--report",str(folder/("p8-"+key+".json"))]
            if key=="upgrade":
                cmd+=["--keda-manifest",str(a.keda_manifest.resolve())]
                if a.keda_archive:
                    cmd+=["--keda-archive",str(a.keda_archive.resolve(strict=True))]
            if key=="manager":
                cmd+=["--baseline",a.baseline]
            subprocess.run(cmd,check=True,cwd=ROOT)
    report=summary(folder,verify=a.action=="verify")
    path=folder/"p8-release.json"
    if a.action=="verify":
        recorded=json.loads(path.read_bytes())
        recorded.pop("sealed_at")
        require(recorded==report,"evidence changed since sealing")
    else:
        save(path,dict(report,sealed_at=datetime.now(timezone.utc).isoformat()))
    print("Local evidence verified. Physical acceptance remains pending.")


if __name__=="__main__":
    main()

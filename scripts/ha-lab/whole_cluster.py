"""Isolated whole-node lab. No published service ports or host volume mounts."""
import base64
import json
from pathlib import Path
import subprocess

from dcs_tls import DCSTLS
from fixture import NODES
from scenarios import APK, Lab, topology

ROOT = Path(__file__).resolve().parents[2]


def certificates(scope):
    raw = subprocess.check_output(["go", "run", "-buildvcs=false", "./scripts/ha-lab/tlsfixture",
                                   scope, "postgres"], cwd=ROOT, timeout=120)
    return {seat: {name[3:]: base64.b64decode(value, validate=True) for name, value in files.items()}
            for seat, files in zip(NODES, json.loads(raw))}


def start_cluster(d, pg, etcd):
    lab = Lab(d, pg, etcd, policy="strict_sync")
    lab._manifest = topology(d.name, "strict_sync", dcs_tls=True)
    lab.dcs_tls = DCSTLS(d.name)
    d.network()
    d.create("probe", APK + "exec sleep 1200", {**pg, **lab.dcs_tls.files("probe")},
             env={"PGPASSWORD": lab.password}, memory=256)
    lab.start_dcs()
    return lab

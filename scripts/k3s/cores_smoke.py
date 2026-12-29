"""Drive enrollment through real K3s servers with isolated fake ECS and SSH."""
import ipaddress
import json
from pathlib import Path
import sys
import tempfile
import time
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compute
import cores
import p8_control as lab
from test_ecs import CONFIG


def exercise(root):
    archive = root/"images.tar"
    lab.docker("save", "-o", str(archive), lab.BOX, "rancher/mirrored-pause:3.6")
    def enroll(kub, join, gateway):
        def call(*args):
            return kub(*args).encode()
        uid = kub("get", "ns", "kube-system", "-o", "jsonpath={.metadata.uid}")
        cfg = compute.initial_policy(uid, compute.nodes.discover(call))
        plan = dict(anchorZone="cn-hangzhou-h", servers=[CONFIG, dict(CONFIG, zone="cn-hangzhou-j")],
                    join=dict(server="https://"+cfg["anchor"]["ip"]+":6443", digest="a"*64,
                              tokenFile="/a", identityFile="/b", knownHosts="/c"), maxMonthlyCents=200000)
        _, reserve = cores.prepare(cfg, plan)
        class Fake:
            cfg = CONFIG
            def __init__(self, slot):
                self.slot, self.rows = slot, []
            def verify_image(self):
                pass
            def quote(self):
                return 100
            def inventory(self):
                return self.rows
            def ensure(self, op, name):
                compute.require(not self.rows, "duplicate creation")
                row = dict(operation=op, hostname=name, ip=str(ipaddress.ip_address(gateway)+10+self.slot),
                           id="i-"+str(self.slot), status="Running")
                self.rows.append(row)
                if self.slot == 0:
                    raise TimeoutError("lost create receipt")
                return row
            def inspect(self, op, name, ident):
                row, = self.rows
                compute.require((op,name,ident) == (row["operation"],row["hostname"],row["id"]), "identity drift")
                return row
        clouds = [Fake(0), Fake(1)]
        def start(settings, name, ip, *, server):
            compute.require(server, "agent bootstrap forbidden")
            join(name, ip)
            if clouds[1].rows and ip == clouds[1].rows[0]["ip"]:
                raise TimeoutError("lost join receipt")
        lost = []
        with patch.object(compute, "credentials"), patch.object(compute, "join_worker", start):
            for i in range(20):
                with compute.checkpoint.locked(root/"state") as journal:
                    pool = compute.Pool(call, journal, cfg, "lab", "shop")
                    if i == 0:
                        pool.pause(True, time.time())
                    try:
                        phase = cores.step(pool, plan, clouds, reserve, time.time())
                    except TimeoutError as err:
                        lost.append(str(err))
                        phase = str(err)
                    print(phase, flush=True)
                    if phase == "complete":
                        compute.require(len(pool.data["cores"]) == 2 and pool.data["paused"]
                                        and lost == ["lost create receipt","lost join receipt"], "recovery failed")
                        pool.pause(False, time.time())
                        return
        raise RuntimeError("enrollment stalled")
    lab.drill(3, archive, enroll=enroll)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        exercise(Path(tmp))
    print("core creation, receipt recovery and cleanup passed")

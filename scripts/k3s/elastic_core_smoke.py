"""Verify compute protection during real one-to-three embedded etcd enrollment."""
import json
from pathlib import Path
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compute
import p8_control as lab


def exercise(root):
    archive = root/"images.tar"
    lab.docker("save", "-o", str(archive), lab.BOX, "rancher/mirrored-pause:3.6")
    policy = {}
    def membership(kub, size):
        def call(*args):
            return kub(*args).encode()
        live = compute.nodes.discover(call)
        compute.require(len(live) == size and all(n["ready"] and n["control"] for n in live),
                        "unexpected control inventory")
        uid = kub("get", "ns", "kube-system", "-o", "jsonpath={.metadata.uid}")
        if size == 1:
            policy.update(compute.initial_policy(uid, live))
        compute.require(uid == policy["cluster"], "cluster identity changed")
        with compute.checkpoint.locked(root/"state") as journal:
            pool = compute.Pool(call, journal, policy, "lab", "shop")
            if size == 1:
                pool.save()
            else:
                try:
                    pool.tick(time.time(), preview=True)
                except ValueError as e:
                    if "control membership changed" not in str(e):
                        raise
                else:
                    raise RuntimeError("unregistered control members accepted")
            if size == 3:
                pool.pause(True, time.time())
                cores = [{k:n[k] for k in ("name", "ip", "uid")} for n in live
                         if n["name"] != policy["anchor"]["name"]]
                pool.bind_cores(cores, time.time())
                pool = compute.Pool(call, journal, policy, "lab", "shop")
                pool.pause(False, time.time())
                pool.check_cores({n["name"]:n for n in live}, pool.data["cores"])
                compute.require(not pool.data["workers"] and not pool.data["pending"], "compute ownership drift")
            print(json.dumps(dict(control=size, registered=len(pool.data.get("cores", []))+1)), flush=True)
    lab.drill(3, archive, membership=membership)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        exercise(Path(tmp))
    print("core membership and cleanup passed")

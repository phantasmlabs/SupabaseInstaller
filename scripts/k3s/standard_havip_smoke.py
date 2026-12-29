"""Offline VRRP drill on three isolated K3s hosts. No cloud API calls."""
import sys
from pathlib import Path
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
import p8_control as lab
import standard_vip_smoke
import standard_havip as vip


def prepare(record, root):
    nodes, address = standard_vip_smoke.reserve(record, root)
    archive = root/"keepalived.tar"
    lab.docker("save","-o",str(archive),vip.IMAGE)
    for node in nodes:
        with archive.open("rb") as source:
            lab.docker("exec","-i",node["name"],"ctr","images","import","-",stdin=source)
    return address


def verify(call, record, root, probe):
    address = (root/"vip-address").read_text()
    data = record["evolution"]["ha"]["identity"]
    names = [node["name"] for node in (data["db"],data["replicas"][0],data["witness"])]
    target = "deployment/"+record["name"]+"-entry-c"

    def check(preferred):
        def serving():
            status = vip.status(call,record,address)
            holder = status["holder"]
            if status["phase"]!="ready" or (holder==names[-1])!=preferred:
                return False
            bound = [n for n in names if address+"/32" in
                     lab.docker("exec",n,"ip","-o","-4","addr","show").split()]
            return bound==[holder] and probe(address)
        lab.wait(serving,75)
        print("Single VRRP owner and external TLS verified",vip.status(call,record,address),flush=True)

    check(True)
    assert not vip.deploy(call,record,address)["changed"]
    start = time.monotonic()
    call("scale",target,"--replicas=0")
    try:
        check(False)
        print("HaVip fallback observed after",round(time.monotonic()-start,1),"s",flush=True)
    finally:
        call("scale",target,"--replicas=1")
    check(True)


def drill(call,args,journal,join):
    import starter_manager_smoke
    import standard_entry_smoke
    starter_manager_smoke.verify(call,args,journal,join)
    standard_entry_smoke.exercise(call,args,journal,"havip")


if __name__=="__main__":
    import v3_smoke
    v3_smoke.run(drill,evolving=True,starter=True,mixed_mib=2048)

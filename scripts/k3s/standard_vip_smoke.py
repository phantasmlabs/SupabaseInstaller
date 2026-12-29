"""Offline build and joint K3s L2 drift drill. Only dedicated Docker internal networks."""
import ipaddress
import json
import os
from pathlib import Path
import shutil
import subprocess
import time

import p8_control as lab
import standard_vip as vip


def reserve(record,root):
    data=record["evolution"]["ha"]["identity"]
    nodes=[data["db"],data["replicas"][0],data["witness"]]
    network=nodes[0]["name"].removesuffix("-db")
    assert network.startswith("sbi-v3-")
    net=json.loads(lab.docker("network","inspect",network))[0]
    assert net["Internal"]
    subnet=ipaddress.ip_network(net["IPAM"]["Config"][0]["Subnet"])
    address=str(subnet[-4])
    assert address not in [row["IPv4Address"].split("/")[0] for row in net["Containers"].values()]
    (root/"vip-address").write_text(address)
    return nodes,address


def prepare(record,root):
    nodes,address=reserve(record,root)
    base=Path(__file__).resolve().parent/"standard_vip_agent"
    work=root/"vip-build"
    work.mkdir()
    arch=lab.docker("version","--format","{{.Server.Arch}}")
    assert arch in ("arm64","amd64")
    env=dict(os.environ,GOARCH=arch,GOOS="linux",CGO_ENABLED="0",GOCACHE="/private/tmp/sbi-vip-go-cache" if Path("/private/tmp").exists() else str(root/"go-cache"))
    subprocess.run(["go","build","-o",str(work/"vip"),"main_linux.go"],cwd=base,check=True,env=env)
    shutil.copy(base/"Dockerfile",work/"Dockerfile")
    lab.docker("build","--network=none","-t",vip.IMAGE,str(work))
    archive=root/"vip-image"
    lab.docker("save","-o",str(archive),vip.IMAGE)
    for n in nodes:
        with archive.open("rb") as f:
            lab.docker("exec","-i",n["name"],"ctr","images","import","-",stdin=f)
    return address


def verify(call,record,root,probe):
    address=(root/"vip-address").read_text()
    name,_,_,nodes=vip.layout(record,address)
    primary=nodes[-1]["name"]
    target="deployment/"+record["name"]+"-entry-c"
    def check(want_c):
        def serving():
            state=vip.status(call,record,address)
            return state["phase"]=="ready" and (state["holder"]==primary)==want_c and probe(address)
        try:
            lab.wait(serving,90)
        except Exception:
            print("VIP status",vip.status(call,record,address),flush=True)
            for slot in "abc":
                try:
                    print(call("logs","deploy/"+name+"-"+slot,"--tail=5").decode(),flush=True)
                except RuntimeError:
                    pass
            raise
        print("VIP verified",address,vip.status(call,record,address)["holder"],flush=True)
    check(True)
    assert not vip.deploy(call,record,address)["changed"]
    start=time.monotonic()
    call("scale",target,"--replicas=0")
    try:
        check(False)
        print("VIP fallback seconds",round(time.monotonic()-start,1),flush=True)
    finally:
        call("scale",target,"--replicas=1")
    check(True)

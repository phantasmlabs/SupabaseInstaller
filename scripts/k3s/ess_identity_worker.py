#!/usr/bin/python3
"""Short-lived, private cloud-init responder. No credentials leave this host."""
import hashlib
import json
from pathlib import Path
import re
import socket
import time
import urllib.request

ANCHOR = "@ANCHOR@"
ROOT = "http://100.100.100.200/latest/"


def proof(nonce):
    if not re.fullmatch("[0-9a-f]{32}",nonce):
        raise ValueError("bad nonce")
    client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    req = urllib.request.Request(ROOT+"api/token",method="PUT",
                                 headers={"X-aliyun-ecs-metadata-token-ttl-seconds":"60"})
    with client.open(req,timeout=2) as res:
        token = res.read().decode()
    def get(item):
        req = urllib.request.Request(ROOT+"dynamic/instance-identity/"+item,
                                     headers={"X-aliyun-ecs-metadata-token":token})
        with client.open(req,timeout=2) as res:
            return res.read().decode().strip()
    algo,key,*_ = Path("/etc/ssh/ssh_host_ed25519_key.pub").read_text().split()
    if algo != "ssh-ed25519":
        raise ValueError("host key missing")
    audience = hashlib.sha256(("sbi-ess-v1:"+nonce+":"+key).encode()).hexdigest()
    return dict(key=key,document=get("document"),signature=get("pkcs7?audience="+audience))


def serve():
    with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as route:
        route.connect((ANCHOR,19443))
        ip = route.getsockname()[0]
    with socket.socket() as listener:
        listener.bind((ip,19443))
        listener.listen(4)
        listener.settimeout(2)
        end = time.monotonic()+180
        while time.monotonic()<end:
            try:
                conn,addr=listener.accept()
                with conn:
                    if addr[0] != ANCHOR:
                        continue
                    conn.settimeout(3)
                    with conn.makefile("rb") as src:
                        nonce=src.readline(34).strip().decode("ascii")
                    conn.sendall(json.dumps(proof(nonce)).encode()+b"\n")
            except (OSError,ValueError):
                continue


if __name__=="__main__":
    serve()

"""Disposable Redis and Sentinel endpoints for the isolated TLS gateway comparison."""
import ipaddress
import json
from pathlib import Path
import re
import secrets
import tempfile

import p8_control as lab
import standard_cache as cache
import standard_redis as redis


def start(stack, docker, node, scope, anon, rest):
    network = node.removesuffix("-app")
    assert re.fullmatch(r"sbi-v3-[a-f0-9]{8}", network)
    details, = json.loads(docker("network","inspect",network))
    assert details["Internal"] and {item["Name"] for item in details["Containers"].values()} >= {node}
    subnet=ipaddress.ip_network(details["IPAM"]["Config"][0]["Subnet"])
    assert subnet.is_private and subnet.prefixlen==24
    hosts=[str(subnet[i]) for i in range(40,45)]
    servers,voters=hosts[:2],hosts[2:]
    directory=Path(stack.enter_context(tempfile.TemporaryDirectory())).resolve()
    password=secrets.token_hex(32)
    (directory/"password").write_text(password)
    def launch(*args):
        cid=docker("run","-d","--pull=never","--read-only","--cap-drop=ALL",*args)
        stack.callback(docker,"rm","-fv",cid)
        return cid
    members={}
    for ip in [*voters,*servers]:
        role="voter" if ip in voters else "server"
        env=dict(SELF=ip,MODE=role,FIRST=servers[0],SECOND=servers[1],VOTERS=" ".join(voters))
        flags=[x for name,value in env.items() for x in ("-e",name+"="+value)]
        members[ip]=launch("--network",network,"--ip",ip,"--tmpfs","/data:mode=0700,size=64m",
            "-v",str(directory/"password")+":/credentials/password:ro",*flags,
            "--entrypoint","sh",redis.IMAGE,"-ec",redis.START)
    def ready():
        for ip in hosts:
            port="26379" if ip in voters else "6379"
            if lab.docker("exec",members[ip],"sh","-ec",
                    'REDISCLI_AUTH="$(cat /credentials/password)" redis-cli --raw -p "$1" ping',"_",port)!="PONG":
                return False
        return True
    lab.wait(ready,seconds=30)
    config=dict(REST_ADDR=rest,CACHE_TABLE="stage4_catalog",CACHE_SCOPE=scope,ANON_KEY=anon,
                LISTEN_ADDR="127.0.0.1:8080",SENTINELS=",".join(ip+":26379" for ip in voters),
                REDIS_SERVERS=",".join(ip+":6379" for ip in servers),REDIS_MASTER="sbi",
                REDIS_PASSWORD=password,SENTINEL_PASSWORD=password)
    file=directory/"cache.env"
    file.write_text("".join(k+"="+v+"\n" for k,v in config.items()))
    return launch("--network","container:"+node,"--env-file",str(file),"--entrypoint","/cache",cache.IMAGE)

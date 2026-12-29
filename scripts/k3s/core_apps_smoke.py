"""Ephemeral, isolated shared Storage and Auth continuity checks."""
from contextlib import contextmanager
import ipaddress
import json
import os
from pathlib import Path
import secrets
import subprocess

import p8_control as lab


@contextmanager
def minio(root, network):
    certs, files = root/"cert",root/"inputs"
    certs.mkdir()
    files.mkdir()
    gateway = lab.docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",network)
    ip = str(ipaddress.ip_address(gateway)+22)
    subprocess.run(["openssl","req","-x509","-nodes","-newkey","rsa:2048","-days","1","-subj","/CN=minio",
                    "-addext","subjectAltName=IP:"+ip,"-keyout",certs/"private.key","-out",certs/"public.crt"],
                   check=True,stderr=subprocess.DEVNULL)
    env = dict(os.environ,MINIO_ROOT_USER=secrets.token_hex(10),MINIO_ROOT_PASSWORD=secrets.token_hex(24))
    fields = dict(GLOBAL_S3_ENDPOINT="https://"+ip+":9000",GLOBAL_S3_BUCKET="shared-objects",REGION="us-east-1",
                  AWS_ACCESS_KEY_ID=env["MINIO_ROOT_USER"],AWS_SECRET_ACCESS_KEY=env["MINIO_ROOT_PASSWORD"])
    fields["ca.crt"] = (certs/"public.crt").read_text()
    for k,v in fields.items():
        (files/k).write_text(v)
        (files/k).chmod(0o600)
    cid = subprocess.check_output(["docker","run","-d","--pull=never","--network",network,"--ip",ip,"--user","0",
        "--tmpfs","/data","-v",str(certs)+":/cert:ro","-e","MINIO_ROOT_USER","-e","MINIO_ROOT_PASSWORD",
        "-e","MINIO_BROWSER=off","cgr.dev/chainguard/minio:latest","server","--certs-dir","/cert","/data"],env=env).decode().strip()
    try:
        yield
    finally:
        lab.docker("rm","-fv",cid)


def verify(call, name, session, gateway=None):
    hosts = {role:json.loads(call("get","service/shop-"+role,"-o","json"))["spec"]["clusterIP"]
             for role in ("auth","storage","realtime")}
    script = Path(__file__).with_name("core_apps_probe.cjs").read_text()
    result = json.loads(call("exec","-i","deployment/"+name,"-c","storage","--","node","-e",script,
                             body=json.dumps(dict(hosts=hosts,session=session,gateway=gateway)).encode()))
    if "failed" in result:
        raise RuntimeError("application check failed: "+result["failed"])
    print("Auth, providers, Storage and Realtime verified on",name,flush=True)
    return result

"""Run the Linux loopback observation client inside the disposable K3s network."""
from contextlib import contextmanager
import base64
import json
from pathlib import Path
import re
import select
import subprocess

import compute_reads
from compute import require


# The standalone K3s image lacks Python. Run the actual client next to the
# server, passing the lab-only config once on stdin, never on disk or argv.
WORKER = r"""
import sys
cfg=json.loads(sys.stdin.buffer.readline())
def connection(config):
    return configured_connection(config,cfg)

LOCAL=Path('/proc/self')
read=wrap(LOCAL,'lab',lambda *a,**kw:b'',reader='shop')
for line in sys.stdin.buffer:
    args,kwargs=json.loads(line)
    raw=base64.b64encode(read(*args,**kwargs)).decode()
    print(time.process_time_ns(),raw,flush=True)
"""


@contextmanager
def observations(call,args):
    server=args.application_node
    require(re.fullmatch(r"sbi-v3-[a-f0-9]{8}-app",server) and args.name=="shop" and args.namespace=="lab",
            "disposable app server required")
    script=Path(compute_reads.__file__).read_text()+WORKER
    cmd=["docker","run","--rm","--pull=never","-i","--read-only","--user","65534:65534","--cap-drop=ALL",
         "--network","container:"+server,"python:3.13-slim","python","-IBu","-c",script]
    stats=dict(directCalls=0,cliFallbacks=0,helperCpuSeconds=0)
    with subprocess.Popen(cmd,stdin=subprocess.PIPE,stdout=subprocess.PIPE) as proc:
        try:
            cfg=json.loads(call("config","view","--raw","--minify","-o","json"))
            proc.stdin.write(json.dumps(cfg).encode()+b"\n")
            def read(*argv,**kw):
                if compute_reads.reader_routes("lab","shop",argv,kw):
                    proc.stdin.write(json.dumps([argv,kw]).encode()+b"\n")
                    proc.stdin.flush()
                    require(select.select([proc.stdout],[],[],10)[0],"inspection timeout")
                    line=proc.stdout.readline()
                    require(line,"observation process exited")
                    cpu,payload=line.rstrip(b"\n").split(b" ",1)
                    stats["helperCpuSeconds"]=int(cpu)/1e9
                    if payload:
                        stats["directCalls"]+=1
                        return base64.b64decode(payload,validate=True)
                    stats["cliFallbacks"]+=1
                return call(*argv,**kw)
            require(json.loads(read("get","namespace/kube-system","-o","json","--request-timeout=4s"))
                    ["metadata"]["uid"]==args.authorize_cluster and stats["directCalls"]==1,"wrong observation endpoint")
            yield read,stats
        finally:
            proc.stdin.close()

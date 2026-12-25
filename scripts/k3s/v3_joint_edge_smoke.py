"""Execute only the hard-coded disposable invoice fixture, with no network egress."""
import base64
import os
from pathlib import Path
import subprocess
import tempfile

import workloads

INVOICE = 'Deno.serve(() => new Response("invoice-v1"))'
PROBE = """
import sys, time, urllib.request, urllib.error
url = 'http://127.0.0.1:9000/invoice'
for i in range(30):
    try:
        urllib.request.urlopen(url,timeout=3)
    except urllib.error.HTTPError as e:
        assert e.code == 401
        break
    except OSError:
        time.sleep(.5)
    else:
        raise AssertionError('unsigned request accepted')
else:
    raise AssertionError('edge worker unavailable')
req=urllib.request.Request(url,headers={'Authorization':'Bearer '+sys.stdin.read()})
assert urllib.request.urlopen(req,timeout=30).read()==b'invoice-v1'
"""


def verify(directory, snapshot):
    files = snapshot["inputs"]["configmap/"+snapshot["functions"]["config"]]["data"]
    if files!={"invoice.index.ts":INVOICE,"main.index.ts":workloads.DISPATCHER.replace("__NAMES__",'["invoice"]')}:
        raise ValueError("expected only the lab function")
    if workloads._sources(directory)!=files:
        raise ValueError("restored function differs")
    pg = snapshot["inputs"]["secret/shop-pg-keys"]["data"]
    signing = base64.b64decode(pg["PGRST_JWT_SECRET"],validate=True).decode()
    token = base64.b64decode(pg["anon"],validate=True)
    with tempfile.TemporaryDirectory(dir=Path("/tmp").resolve()) as tmp:
        root = Path(tmp)
        for entry,text in files.items():
            name,module = entry.split(".",1)
            (root/name).mkdir()
            (root/name/module).write_text(text)
        cid = subprocess.check_output(["docker","run","--pull=never","-d","--network","none","--user","0",
            "-e","HA_EDGE_JWT_SECRET","-v",str(root)+":/home/deno/functions:ro",
            "--entrypoint","/usr/local/bin/edge-runtime",workloads.FUNCTIONS_IMAGE,
            "start","--main-service","/home/deno/functions/main"],
            env=dict(os.environ,HA_EDGE_JWT_SECRET=signing)).decode().strip()
        try:
            subprocess.run(["docker","run","--pull=never","--rm","-i","--network","container:"+cid,
                            "--entrypoint","python3","sbi-ecs:patroni","-c",PROBE],input=token,check=True,timeout=60)
        finally:
            subprocess.run(["docker","rm","-fv",cid],check=True,stdout=subprocess.DEVNULL)
    print("restored Edge Runtime rejected unsigned request and accepted restored token",flush=True)

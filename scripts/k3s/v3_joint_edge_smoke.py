"""Execute only the hard-coded disposable invoice fixture, with no network egress."""
import base64
import os
from pathlib import Path
import subprocess
import tempfile

import workloads

INVOICE = 'Deno.serve(() => new Response("invoice-v1"))'
PROBE = """
const url='http://127.0.0.1:9000/invoice'
async function check(){
  const token=require('node:fs').readFileSync(0,'utf8')
  for(let i=0;i<30;i++){
    let response
    try {
      response=await fetch(url,{redirect:'error',signal:AbortSignal.timeout(3000)})
    } catch {
      await new Promise(done=>setTimeout(done,500))
      continue
    }
    if(response.status!==401)throw Error('unsigned request accepted')
    await response.text()
    const signed=await fetch(url,{headers:{Authorization:'Bearer '+token},redirect:'error',
                                  signal:AbortSignal.timeout(30000)})
    if(!signed.ok || await signed.text()!=='invoice-v1')throw Error('incorrect restored function')
    return
  }
  throw Error('edge worker unavailable')
}
check().catch(()=>process.exit(1))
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
                            "--read-only","--cap-drop=ALL","--user","node",
                            "node:24-alpine","node","-e",PROBE],input=token,check=True,timeout=60)
        finally:
            subprocess.run(["docker","rm","-fv",cid],check=True,stdout=subprocess.DEVNULL)
    print("restored Edge Runtime rejected unsigned request and accepted restored token",flush=True)

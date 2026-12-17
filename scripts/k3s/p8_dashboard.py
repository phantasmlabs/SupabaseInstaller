"""Drive a real cluster Manager on loopback with the P8 application snapshot."""
import argparse
import base64
from http.cookiejar import CookieJar
import json
import os
from pathlib import Path
import runpy
import secrets
import subprocess
import tempfile
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parents[2]


def verify(snapshot):
    running = runpy.run_path(str(ROOT/"scripts/test-manager-upgrade.py"))["running"]
    with tempfile.TemporaryDirectory(prefix="p8dashboard-") as tmp:
        root = Path(tmp)
        binary = root/"manager"
        subprocess.run(["go","build","-o",binary,"./apps/manager/cmd/manager"],cwd=ROOT,check=True)
        path = root/"status.json"
        path.write_text(json.dumps(snapshot))
        env = dict(PATH=os.environ["PATH"],MASTER_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
                   PROVISIONER_TOKEN=secrets.token_hex(32),PROVISIONER_URL="http://127.0.0.1:1",
                   MANAGER_MODE="cluster", HA_ELASTIC_SNAPSHOT=str(path),
                   FUNCTION_UPLOAD_SPOOL_DIR=str(root/"uploads"),TMPDIR=tmp,SECURE_COOKIES="false")
        with running(binary,env,root/"dashboard.db") as (api,settings):
            origin = settings["PUBLIC_ORIGIN"]
            login = dict(username="operator",password=secrets.token_hex(24))
            api("setup",login)
            try:
                api("ha/elastic")
            except urllib.error.HTTPError as e:
                if e.code!=401:
                    raise
            else:
                raise RuntimeError("unauthenticated snapshot")
            client = urllib.request.build_opener(urllib.request.ProxyHandler({}),
                                                  urllib.request.HTTPCookieProcessor(CookieJar()))
            req = urllib.request.Request(origin+"/api/session",data=json.dumps(login).encode(),
                                         headers={"Origin":origin,"Content-Type":"application/json"})
            with client.open(req,timeout=6) as r:
                if r.status!=201:
                    raise RuntimeError("login failed")
            def read(route):
                with client.open(origin+"/api/"+route,timeout=6) as r:
                    return json.load(r)
            if read("session").get("elastic") is not True:
                raise RuntimeError("missing capability")
            record = read("ha/elastic")
            if record.get("stale") is not False or any(record.get(k)!=v for k,v in snapshot.items()):
                raise RuntimeError("stale or mismatched dashboard")
            path.write_text(json.dumps(dict(snapshot,at=1)))
            if read("ha/elastic").get("stale") is not True:
                raise RuntimeError("expired data treated as live")
    return dict(status="passed",cleanup=True,scope="loopback",anonymous_denied=True,
                stale_recognized=True,source_at=snapshot["at"],application=snapshot["application"])


if __name__=="__main__":
    parser=argparse.ArgumentParser()
    parser.add_argument("--report",type=Path,required=True)
    args=parser.parse_args()
    source=json.loads(args.report.with_name("p8-upgrade.json").read_text())["dashboard"]
    result=verify(source)
    with args.report.open("x") as f:
        json.dump(result,f,indent=2)
        f.write("\n")

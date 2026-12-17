"""Standalone Manager login through the real Unix bridge. No cloud or Kubernetes calls."""
import base64
from http.cookiejar import CookieJar
import json
import os
from pathlib import Path
import runpy
import secrets
import subprocess
import sys
import tempfile
import urllib.error
import urllib.request
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compute
from test_ecs import CONFIG

ROOT = Path(__file__).resolve().parents[2]


def main():
    running = runpy.run_path(str(ROOT/"scripts/test-manager-upgrade.py"))["running"]
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="sbi-") as td:
        root = Path(td)
        socket = root/"controller.sock"
        binary = root/"manager"
        state = root/"state"
        cfg = dict(cluster="test", anchor=dict(name="server", uid="a", ip="10.0.0.1"),
                   minNodes=1, maxNodes=3, workers=[], ecs=dict(CONFIG, maxHourlyCents=100),
                   ecsTemplates={"large":dict(CONFIG, instanceType="ecs.g7.xlarge", maxHourlyCents=100)}, maxMonthlyCents=148800)
        def factory(journal):
            return compute.Pool(None, journal, cfg, "private", "shop")
        with compute.checkpoint.locked(state) as journal:
            factory(journal).save()
        subprocess.run(["go", "build", "-o", binary, "./apps/manager/cmd/manager"], cwd=ROOT, check=True)
        env = dict(PATH=os.environ["PATH"], MASTER_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
                   PROVISIONER_TOKEN=secrets.token_hex(32), PROVISIONER_URL="http://127.0.0.1:1",
                   MANAGER_MODE="standalone", ELASTIC_COMPUTE_SOCKET=str(socket),
                   FUNCTION_UPLOAD_SPOOL_DIR=str(root/"uploads"), TMPDIR=td, SECURE_COOKIES="false")
        # Host and client run as the same non-container test user.
        with patch.object(os, "chown"), compute.compute_control.serve(socket, state, factory, cfg), \
                running(binary, env, root/"manager.db") as (api, settings):
            origin = settings["PUBLIC_ORIGIN"]
            login = dict(username="operator", password=secrets.token_hex(24))
            api("setup", login)
            client = urllib.request.build_opener(urllib.request.ProxyHandler({}),
                urllib.request.HTTPCookieProcessor(CookieJar()))
            headers = {"Origin":origin, "Content-Type":"application/json"}
            def request(path, data=None):
                req = urllib.request.Request(origin+"/api/"+path, headers=headers,
                    data=json.dumps(data).encode() if data else None)
                with client.open(req, timeout=6) as response:
                    return json.load(response)
            session = request("session", login)
            headers["X-CSRF-Token"] = session["csrfToken"]
            view = request("host/compute")
            for action in ("pause", "template", "limits", "revoke", "resume"):
                change = dict(action=action, revision=view["revision"], operation=view["operation"])
                if action == "template":
                    change.update(template="large")
                if action == "limits":
                    change.update(maxNodes=2, monthly=74400)
                view = request("host/compute", change)
            compute.require(not view["paused"] and not view["purchases"] and view["revision"] == 5
                            and view["template"] == "large" and "private-lab" not in json.dumps(view)
                            and view["monthly"] == 74400 and view["maxNodes"] == 2, "policy mismatch")
            try:
                request("host/compute", change)
            except urllib.error.HTTPError as err:
                if err.code != 409:
                    raise
            else:
                raise RuntimeError("stale update accepted")
        with compute.checkpoint.locked(state) as journal:
            compute.require(factory(journal).cfg["ecs"]["instanceType"] == "ecs.g7.xlarge", "lost template")
            compute.require(factory(journal).cfg["maxNodes"] == 2, "lost policy after restart")
        print("Manager login, pause, template, limits, revoke, resume, stale update rejection and reopen passed")


if __name__ == "__main__":
    main()

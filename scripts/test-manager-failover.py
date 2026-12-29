"""Local ephemeral Compose drill. No Provisioner socket, host ports or real data."""
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import time
import base64

ROOT = Path(__file__).resolve().parents[1]
OVERRIDE = """
services:
  manager:
    restart: "no"
    depends_on: !reset {}
    environment:
      PROVISIONER_URL: http://manager-front:8080
      SOCIAL_GATEWAY_ORIGIN: https://login.example.test
      HA_SOCIAL_SERVER_ID: 0123456789abcdef0123456789abcdef
      HA_SOCIAL_API_ORIGIN: https://api.example.test
      HA_SOCIAL_ADMIN_ORIGIN: https://admin.example.test
      HA_SOCIAL_SITE_ORIGIN: https://app.example.test
    volumes:
      - social-ipc:/run/social
    healthcheck:
      interval: 1s
  manager-front:
    ports: !reset []
    tmpfs: ["/tmp:mode=1777,exec"]
    volumes:
      - social-ipc:/run/social:ro
    depends_on: !reset {}
    healthcheck:
      interval: 1s
volumes:
  social-ipc:
networks:
  frontend:
    internal: true
"""


def main():
    endpoint = os.getenv("DOCKER_HOST") or subprocess.check_output(
        ["docker","context","inspect","--format","{{.Endpoints.docker.Host}}"],text=True)
    if not endpoint.startswith("unix:///") or os.getenv("DOCKER_CONTEXT"):
        raise RuntimeError("local Docker socket required")
    project = "sbi-mgr-" + secrets.token_hex(12)
    env = dict(os.environ, MANAGER_IMAGE_TAG=os.getenv("SOCIAL_TEST_TAG","ha-acceptance"),
               MASTER_ENCRYPTION_KEY=base64.b64encode(secrets.token_bytes(32)).decode(),
               PROVISIONER_TOKEN=secrets.token_hex(32),MANAGER_MODE="cluster",
               PUBLIC_ORIGIN="https://manager.example.test")
    with tempfile.TemporaryDirectory() as tmp:
        overlay = Path(tmp)/"override.yml"
        overlay.write_text(OVERRIDE)
        arch=subprocess.check_output(["docker","version","--format","{{.Server.Arch}}"],text=True).strip()
        helper=Path(tmp)/"grant-test"
        subprocess.run(["go","test","-c","-tags","grantlab","-o",str(helper),"./apps/manager/internal/socialstate"],
                       cwd=ROOT,env=dict(os.environ,GOOS="linux",GOARCH=arch,CGO_ENABLED="0"),check=True)
        def compose(*args,check=True):
            return subprocess.run(["docker","compose","--env-file","/dev/null","-p",project,
                "-f","deploy/docker-compose.yml","-f","deploy/docker-compose.manager-ha.yml",
                "-f",str(overlay),*args],env=env,cwd=ROOT,text=True,stdout=subprocess.PIPE,
                check=check,timeout=100).stdout.strip()

        def active():
            owners=[]
            for cid in compose("ps","-q","manager").splitlines():
                result=subprocess.run(["docker","exec",cid,"sh","-ec",
                    'for fd in /proc/1/fd/*; do if [ "$(readlink "$fd")" = /var/lib/supabase-manager/manager.db ]; then exit 0; fi; done; exit 1'])
                if result.returncode==0:
                    owners.append(cid)
            if len(owners)!=1:
                raise RuntimeError("expected exactly one active worker")
            return owners[0]

        def status():
            raw=compose("exec","-T","manager-front","wget","-qO-","http://127.0.0.1:8080/api/setup/status",check=False)
            return json.loads(raw)["required"] if raw else None

        try:
            compose("up","-d","--no-build","--pull","never","--wait","--wait-timeout","45","manager","manager-front")
            if len(compose("ps","-q","manager").splitlines())!=2 or status() is not True:
                raise RuntimeError("bad initial state")
            front=compose("ps","-q","manager-front")
            subprocess.run(["docker","exec","-i",front,"sh","-ec","cat >/tmp/grant-test; chmod 700 /tmp/grant-test"],
                           input=helper.read_bytes(),check=True)
            old=active()
            data=json.dumps(dict(username="operator",password=secrets.token_hex(24)+"Az!"))
            compose("exec","-T","manager-front","wget","-qO","/dev/null","--header=Origin: https://manager.example.test",
                    "--header=Content-Type: application/json","--post-data="+data,"http://127.0.0.1:8080/api/setup")
            if status() is not False:
                raise RuntimeError("admin was not committed")
            for turn in range(2):
                compose("exec","-T","-e","PHASE=issue","manager-front","/tmp/grant-test","-test.run","^TestWorkerBridge$")
                start=time.monotonic()
                subprocess.run(["docker","kill",old],check=True,stdout=subprocess.DEVNULL)
                while status() is not False:
                    if time.monotonic()-start>15:
                        raise RuntimeError("takeover timed out")
                    time.sleep(.25)
                elapsed=time.monotonic()-start
                new=active()
                compose("exec","-T","-e","PHASE=take","manager-front","/tmp/grant-test","-test.run","^TestWorkerBridge$")
                subprocess.run(["docker","start",old],check=True,stdout=subprocess.DEVNULL)
                time.sleep(1)
                if new==old or active()!=new or status() is not False:
                    raise RuntimeError("returning worker displaced owner")
                print("Takeover",turn+1,"verified in",round(elapsed,2),"seconds",flush=True)
                old=new
        finally:
            compose("down","--volumes","--timeout","5")


if __name__=="__main__":
    main()

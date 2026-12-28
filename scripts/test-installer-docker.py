"""Run the verified native Linux upgrade kit in a private Compose project.

Only local cached base images, a synthetic 064 catalog and a new Manager volume.
No host Docker socket, external network, published ports or production config.
"""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import runpy
import secrets
import subprocess
import tempfile

stage = runpy.run_path(str(Path(__file__).with_name("test-installer-staging.py")))
ROOT = stage["ROOT"]
DATA = "/var/lib/supabase-manager"
ORIGIN = "http://127.0.0.1:8080"


def exercise(kit, work, base):
    receipt = json.loads((kit/"release.json").read_text())
    platform = subprocess.check_output(["docker","version","--format","{{.Server.Os}}/{{.Server.Arch}}"],text=True).strip()
    assert platform==receipt["platform"] and not receipt["runtimeUpgrade"]
    sums = {name:digest for digest,name in (line.split("  ",1) for line in (kit/"SHA256SUMS").read_text().splitlines())}
    for name in ("bin/manager","bin/provisioner"):
        assert (kit/name).resolve()==kit/name and hashlib.sha256((kit/name).read_bytes()).hexdigest()==sums[name]

    # The setup and rollback logins use the exact historical binary.
    source = work/"source"
    source.mkdir()
    tree=subprocess.check_output(["git","archive",stage["BASES"]["standalone"],"go.mod","go.sum","apps/manager","internal"],cwd=ROOT)
    subprocess.run(["tar","-xf","-"],cwd=source,input=tree,check=True)
    old=work/"old-manager"
    stage["build"](source,old)
    key=base64.b64encode(os.urandom(32)).decode()
    token=secrets.token_hex(32)
    env=dict(PATH=os.environ["PATH"],MASTER_ENCRYPTION_KEY=key,PROVISIONER_TOKEN=token,
             PROVISIONER_URL="http://127.0.0.1:1",FUNCTION_UPLOAD_SPOOL_DIR=str(work/"spool"))
    auth=dict(username="operator",password="Zz!"+secrets.token_hex(22))
    db=work/"manager.db"
    with stage["running"](old,env,db) as (api,_):
        api("setup",auth)
    stage["seed_local"](db)
    baseline=stage["inspect"](db,64)
    db.chmod(0o644)  # Synthetic, below a private dir, readable by the image's non-root UID.

    common=dict(pull_policy="never",read_only=True,cap_drop=["ALL"],security_opt=["no-new-privileges:true"],
                tmpfs=["/tmp:mode=1777,size=32m"])
    def health(port,probe):
        return dict(test=["CMD","wget","-q","--spider",f"http://127.0.0.1:{port}/health/{probe}"],
                    interval="2s",timeout="2s",retries=12)
    def mount(binary):
        return f"{kit}/bin/{binary}:/usr/local/bin/{binary}:ro"
    manager=dict(common,image="supabase-manager:"+base,volumes=[mount("manager"),f"{db}:/seed.db:ro","catalog:"+DATA],
                 environment=dict(PROVISIONER_TOKEN=token,MASTER_ENCRYPTION_KEY=key,PROVISIONER_URL="http://provisioner:9090",
                                  PUBLIC_ORIGIN=ORIGIN,SBI_EXPECT_EXISTING_MANAGER="1",
                                  MANAGER_DATABASE_PATH=DATA+"/next/manager.db"),
                 healthcheck=health(8080,"ready"))
    worker=dict(common,image="supabase-provisioner:"+base,volumes=[mount("provisioner")],
                environment=dict(MANAGER_TOKEN=token,PROJECT_ROOT="/tmp/projects",DOCKER_HOST="unix:///tmp/absent.sock"),
                healthcheck=health(9090,"live"))
    plan=dict(services=dict(manager=manager,provisioner=worker),networks=dict(default=dict(internal=True)),volumes=dict(catalog={}))
    file=work/"compose.json"
    file.write_text(json.dumps(plan))
    prefix=["docker","compose","-p","sbi-check-"+secrets.token_hex(8),"-f",str(file)]
    def compose(*args,data=b""):
        proc=subprocess.run([*prefix,*args],cwd=work,input=data,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=95)
        if proc.returncode:
            raise RuntimeError("Compose "+args[0]+" failed. Exit "+str(proc.returncode))
        return proc.stdout
    once=("run","--rm","-T","--no-deps")
    def login():
        response=compose("exec","-T","manager","sh","-ec",
            'umask 077; cat >/tmp/payload; wget -qO- --header="Origin: '+ORIGIN+'" '
            '--header="Content-Type: application/json" --post-file=/tmp/payload '+ORIGIN+'/api/session',
            data=json.dumps(auth).encode())
        assert json.loads(response)["username"]=="operator"
    try:
        compose(*once,"--entrypoint","sh","manager","-ec",'test "$(id -u)" != 0; umask 077; cp /seed.db '+DATA+'/manager.db')
        compose(*once,"-e","MANAGER_DATABASE_PATH="+DATA+"/manager.db","manager","stage-upgrade",DATA+"/next",data=key.encode())
        compose("up","-d","--no-build","--wait","--wait-timeout","45")
        html=compose("exec","-T","manager","wget","-qO-",ORIGIN+"/")
        assert b"/assets/" in html and b"<script" in html
        login()
        compose("stop","manager")
        compose(*once,"manager","stage-rollback",DATA+"/manager.db",DATA+"/back",data=key.encode())
        restored=work/"back.db"
        restored.write_bytes(compose(*once,"--entrypoint","cat","manager",DATA+"/back/manager.db"))
        stage["inspect"](restored,64,baseline)
        with stage["running"](old,env,restored) as (api,_):
            assert api("session",auth)["username"]=="operator"
        print("PASS: Linux Manager and Provisioner ready, embedded UI, login, protected volume rollback and 064 login")
    finally:
        compose("down","--volumes","--timeout","8")


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("kit",type=Path,help="Unpacked kit from a separately authenticated release")
    parser.add_argument("--base",default="sbi-live",help="Local Manager and Provisioner image tag")
    args=parser.parse_args()
    if not __debug__:
        raise RuntimeError("assertions required")
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as tmp:
        exercise(args.kit.resolve(strict=True),Path(tmp).resolve(),args.base)

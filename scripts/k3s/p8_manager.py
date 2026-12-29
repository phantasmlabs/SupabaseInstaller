"""Standalone Manager binary/UI upgrade smoke test with a private Compose project."""
import argparse
import base64
import hashlib
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
import time

ROOT = Path(__file__).resolve().parents[2]


def run(*cmd, cwd=ROOT, env=None):
    return subprocess.run(cmd, cwd=cwd, env=env, check=True, stdout=subprocess.PIPE,
                          timeout=600).stdout.decode().strip()


def check(condition, label):
    if not condition:
        raise RuntimeError(label)


def build(work):
    for name in ("internal", "apps/manager"):
        shutil.copytree(ROOT / name, work / name, ignore=shutil.ignore_patterns(".git", "dist"))
    for name in ("go.mod", "go.sum"):
        shutil.copyfile(ROOT / name, work / name)
    assets = work / "apps/manager/webdist/dist"
    run("npm", "run", "build", "--workspace", "apps/web", "--", "--outDir", str(assets))
    arch = run("docker", "version", "--format", "{{.Server.Arch}}")
    check(arch in ("arm64", "amd64"), "unsupported Docker architecture")
    run("go", "build", "-trimpath", "-ldflags=-s -w", "-o", "manager", "./apps/manager/cmd/manager",
        cwd=work, env=dict(os.environ, GOOS="linux", GOARCH=arch, CGO_ENABLED="0", GOWORK="off"))
    return (assets / "index.html").read_bytes()


def exercise(work, image, seconds):
    index = build(work)
    project = "p8manager" + secrets.token_hex(6)
    env = {k:v for k,v in os.environ.items() if not k.startswith("COMPOSE_")}
    env.update(MASTER_ENCRYPTION_KEY=base64.b64encode(os.urandom(32)).decode(),
               PROVISIONER_TOKEN=secrets.token_hex(32))
    user = dict(username="p8admin", password=secrets.token_hex(24))
    origin = "http://localhost:8080"
    compose = ["docker", "compose", "--env-file", "/dev/null", "-p", project, "-f", "lab.json"]
    def dc(*args):
        return run(*compose, *args, cwd=work, env=env)
    service = dict(image=image, pull_policy="never", read_only=True, cap_drop=["ALL"],
                   security_opt=["no-new-privileges:true"], tmpfs=["/tmp:size=32m,mode=1777"],
                   ports=["127.0.0.1::8080"], volumes=["state:/var/lib/supabase-manager"],
                   environment=["MASTER_ENCRYPTION_KEY","PROVISIONER_TOKEN","MANAGER_MODE=standalone",
                                "MANAGER_LISTEN_ADDR=0.0.0.0:8080","PUBLIC_ORIGIN="+origin,"SECURE_COOKIES=false"])
    def save():
        (work/"lab.json").write_text(json.dumps(dict(services=dict(manager=service), volumes=dict(state={}))))
    def call(path, status=200, body=None, cookie=""):
        c = HTTPConnection("127.0.0.1", port, timeout=5)
        try:
            c.request("POST" if body else "GET", path, json.dumps(body) if body else None,
                      {"Origin":origin,"Content-Type":"application/json","Cookie":cookie})
            r = c.getresponse()
            data = r.read()
            check(r.status == status, f"{path} HTTP {r.status}")
            return data, r.getheader("Set-Cookie","").split(";")[0]
        finally:
            c.close()
    stages = []
    save()
    try:
        for stage in ("baseline", "upgrade", "rollback", "reapply"):
            current = stage in ("upgrade","reapply")
            service["volumes"] = ["state:/var/lib/supabase-manager"]
            if current:
                service["volumes"].append("./manager:/usr/local/bin/manager:ro")
            save()
            start = time.monotonic()
            dc("up","-d","--force-recreate","--no-build","--pull","never")
            port = int(dc("port","manager","8080").split(":")[-1])
            for attempt in range(80):
                try:
                    required = json.loads(call("/api/setup/status")[0])["required"]
                    break
                except OSError:
                    time.sleep(.25)
            else:
                raise RuntimeError("Manager did not become ready")
            check(required is (stage=="baseline"), "setup marker lost")
            if required:
                call("/api/setup",201,user)
            _,cookie = call("/api/session",201,user)
            check(cookie and json.loads(call("/api/session",cookie=cookie)[0])["username"]==user["username"],
                  "administrator not preserved")
            call("/api/ha/elastic",404,cookie=cookie)
            home = call("/")[0]
            check(home==index if current else home!=index, "unexpected web bundle")
            sample = dict(stage=stage, ready_ms=round(1000*(time.monotonic()-start)),
                          index_sha256=hashlib.sha256(home).hexdigest())
            stages.append(sample)
            if stage=="upgrade":
                start = time.monotonic()
                latency = []
                while time.monotonic()-start < seconds:
                    t = time.monotonic()
                    data,_ = call("/api/projects", cookie=cookie)
                    check(json.loads(data)["projects"] in (None,[]), "unexpected project state")
                    latency.append((time.monotonic()-t)*1000)
                    time.sleep(.04)
                check(len(latency)>=seconds*5,"sustained load too low")
                sample.update(requests=len(latency),duration_s=round(time.monotonic()-start,2),
                              p95_ms=round(sorted(latency)[int(.95*len(latency))],2),errors=0)
    finally:
        dc("down","-v","--timeout","10")
    for kind in ("container","volume","network"):
        check(not run("docker",kind,"ls","-q",*(["-a"] if kind=="container" else []),
                      "--filter","label=com.docker.compose.project="+project),"Compose cleanup incomplete")
    return dict(status="passed",scope="local-docker",cleanup=True,stages=stages,baseline=image,
                binary_sha256=hashlib.sha256((work/"manager").read_bytes()).hexdigest())


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--baseline",default="supabase-manager:ecs-lab-20261215")
    parser.add_argument("--seconds",type=int,default=120)
    parser.add_argument("--report",type=Path,required=True)
    args = parser.parse_args()
    check(1<=args.seconds<=3600 and not args.report.exists(),"new report and bounded duration required")
    image = run("docker","image","inspect","--format","{{.Id}}",args.baseline)
    with tempfile.TemporaryDirectory(prefix="p8manager-") as tmp:
        result = exercise(Path(tmp),image,args.seconds)
    with args.report.open("x") as f:
        json.dump(result,f,indent=2)
    print(json.dumps(result))

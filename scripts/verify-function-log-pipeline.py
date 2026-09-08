#!/usr/bin/env python3
"""Verify real runtime callbacks, collector persistence, and upgrade recovery.

Requires Go, Python 3, Docker, and the image used by verify-edge-event-worker.sh.
Only creates disposable containers, an isolated network, and temporary data.
"""
import json
import http.client
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
import uuid

ROOT = Path(__file__).resolve().parent.parent
IMAGE = "supabase/edge-runtime:v1.74.0"


def run(*args, timeout=30, env=None):
    return subprocess.run(args, cwd=ROOT, env=env, check=True, text=True,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                          timeout=timeout).stdout.strip()


def wait_for(description, check, timeout=30):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return
        time.sleep(0.25)
    raise RuntimeError("timed out: " + description)


def main():
    arch = run("docker", "info", "--format", "{{.Architecture}}")
    arch = {"aarch64": "arm64", "x86_64": "amd64"}.get(arch, arch)
    run("docker", "image", "inspect", IMAGE)
    prefix = "function-log-pipeline-" + uuid.uuid4().hex[:12]
    created = []
    network_created = False
    with tempfile.TemporaryDirectory(prefix=prefix) as directory:
        temp = Path(directory)
        for child in ["main", "functions/hello", "logs"]:
            (temp / child).mkdir(parents=True)
        (temp / "project.env").write_text("")
        (temp / "functions.env").write_text("")
        (temp / "logs/health.json").write_text(json.dumps({
            "version": 1, "updatedAt": "2026-01-01T00:00:00Z",
            "health": {"status": "incompatible", "dropped": 0, "rejected": 0, "detail": ""},
            "reportIds": ["old-runtime-incompatible"],
        }))
        (temp / "main/index.ts").write_text("""
Deno.serve(async (req) => {
  const worker = await EdgeRuntime.userWorkers.create({
    servicePath: "/home/deno/functions/hello", memoryLimitMb: 150,
    workerTimeoutMs: 60000, noModuleCache: false, importMapPath: null, envVars: [],
  });
  return worker.fetch(req);
});
""")
        (temp / "functions/hello/index.ts").write_text("""
Deno.serve(() => {
  console.log("PIPELINE_INFO");
  console.warn("PIPELINE_WARN");
  console.error("PIPELINE_ERROR");
  return new Response("ok");
});
""")
        run("go", "build", "-o", str(temp / "collector"),
            "./apps/provisioner/cmd/provisioner", timeout=180,
            env={**os.environ, "CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": arch})
        try:
            # Use a dedicated bridge with only a loopback-published test port.
            # Docker internal networks do not publish ports on every engine.
            run("docker", "network", "create", prefix)
            network_created = True
            collector = prefix + "-collector"
            created.append(collector)
            run("docker", "run", "-d", "--name", collector, "--network", prefix,
                "--network-alias", "function-log-collector",
                "-v", f"{temp}:/test", "--entrypoint", "/test/collector",
                "-e", "PROVISIONER_MODE=function-log-collector",
                "-e", "FUNCTION_LOG_PROJECT_ID=verification",
                "-e", "FUNCTION_LOG_DATABASE_PATH=/test/logs/function-logs.db",
                "-e", "FUNCTION_LOG_FUNCTIONS_ROOT=/test/functions",
                "-e", "FUNCTION_LOG_PROJECT_ENV=/test/project.env",
                "-e", "FUNCTION_LOG_FUNCTIONS_ENV=/test/functions.env", IMAGE)
            wait_for("collector startup", lambda: (temp / "logs/function-logs.read.db").exists())
            assert json.loads((temp / "logs/health.json").read_text())["health"]["status"] == "incompatible"

            functions = prefix + "-functions"
            created.append(functions)
            run("docker", "run", "-d", "--name", functions, "--network", prefix,
                "-p", "127.0.0.1::9000", "-e", "FUNCTION_LOG_PROJECT_ID=verification",
                "-v", f"{temp}/main:/main:ro",
                "-v", f"{temp}/functions:/home/deno/functions:ro",
                "-v", f"{ROOT}/internal/templates/manager/function-logs/event-worker:/adapter:ro",
                IMAGE, "start", "--main-service", "/main", "--event-worker", "/adapter")
            port = run("docker", "port", functions, "9000/tcp").rsplit(":", 1)[1]

            def invoke():
                try:
                    with urllib.request.urlopen(f"http://127.0.0.1:{port}/hello", timeout=2) as response:
                        return response.status == 200 and response.read() == b"ok"
                except (urllib.error.URLError, http.client.HTTPException, OSError):
                    return False

            wait_for("real function invocation", invoke)
            wait_for("persisted health recovery", lambda:
                     json.loads((temp / "logs/health.json").read_text())["health"]["status"] == "healthy")

            def collected():
                with sqlite3.connect(f"file:{temp}/logs/function-logs.read.db?mode=ro", uri=True) as db:
                    rows = db.execute("SELECT function_name,event_type,level,message FROM function_logs").fetchall()
                return all(row[0] == "hello" for row in rows) and all(
                    any(row[1] == kind and row[2] == level and marker in row[3] for row in rows)
                    for kind, level, marker in [
                        ("Boot", "info", ""), ("Log", "info", "PIPELINE_INFO"),
                        ("Log", "warn", "PIPELINE_WARN"), ("Log", "error", "PIPELINE_ERROR"),
                    ])
            wait_for("real callbacks in reader snapshot", collected)
            print("PASS: real Boot/Log callbacks, levels, attribution, SQLite snapshot, and persisted incompatibility recovery")
        finally:
            for container in reversed(created):
                run("docker", "rm", "-f", container)
            if network_created:
                run("docker", "network", "rm", prefix)


if __name__ == "__main__":
    main()

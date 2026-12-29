#!/usr/bin/env python3
"""Exercise offline export and recovery in disposable, networkless Docker fixtures."""
import argparse
import datetime
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[2]
PACKAGE = Path("apps/provisioner/internal/dbbackup")
IMAGES = ("supabase/postgres:17.6.1.136", "public.ecr.aws/supabase/postgres:17.6.1.156")


def trial(image, overlay, env):
    run = subprocess.run(
        ["go", "test", "-count=1", "-v", "-tags=integration,p8restore",
         "-overlay=" + str(overlay), "-run", "^Test(P8IsolatedRestore|RestorePointDocker)$",
         "./" + str(PACKAGE)], env=dict(env, SBI_TEST_BACKUP_IMAGE=image), cwd=ROOT,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    lines = run.stdout
    if run.returncode or not all("--- PASS: "+x+" (" in lines for x in (
            "TestP8IsolatedRestore", "TestRestorePointDocker")):
        print(lines[-2000:], file=sys.stderr)
        raise ValueError("offline recovery test failed or skipped on " + image)
    return parse(image, lines)


def parse(image, lines):
    match = re.search(r"isolated verified restore (\d+) ms, source removed, (\d+) objects", lines)
    row = json.loads(re.search(r"P8_REPORT (\{[^\n]+\})", lines).group(1))
    if row["image"] != image or not match or int(match[2]) < 1:
        raise ValueError("missing recovery evidence for " + image)
    row.update(local_point_restore_ms=int(match[1]), storage_objects=int(match[2]),
               linux_xattr_bridge="Linux tmpfs and JSON xattr bridge" in lines,
               cli_restart_rls_storage_functions=True)
    return row


def run():
    env = os.environ.copy()
    for key in ("PROJECT_ROOT", "PROVISIONER_MODE", "MANAGER_TOKEN", "PROVISIONER_TOKEN",
                "DATABASE_BACKUP_KEY_FILE", "DATABASE_BACKUP_ROOT", "SBI_TEST_BACKUP_IMAGE"):
        env.pop(key, None)
    base = "/private/tmp" if sys.platform == "darwin" else None
    with tempfile.TemporaryDirectory(prefix="p8restore-", dir=base) as folder:
        env["TMPDIR"] = folder
        overlay = Path(folder) / "overlay.json"
        overlay.write_text(json.dumps({"Replace": {
            str(ROOT / PACKAGE / "p8_restore_test.go"): str(Path(__file__).resolve().with_name("p8_restore_test.go"))
        }}))
        rows = [trial(image, overlay, env) for image in IMAGES]
    return dict(status="passed", scope="local-docker", cleanup=True,
                completed_at=datetime.datetime.now(datetime.timezone.utc).isoformat(),
                rpo_ms=max(row["rpo_ms"] for row in rows),
                rto_ms=max(row["rto_ms"] for row in rows), trials=rows)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--report", type=Path, help="write JSON atomically to this path")
    args = parser.parse_args()
    data = json.dumps(run(), indent=2, sort_keys=True)+"\n"
    if args.report:
        with tempfile.NamedTemporaryFile(mode="w", dir=args.report.parent, delete=False) as f:
            temp = Path(f.name)
            try:
                f.write(data)
                f.flush()
                os.fsync(f.fileno())
                os.replace(temp, args.report)
            finally:
                temp.unlink(missing_ok=True)
    sys.stdout.write(data)


if __name__ == "__main__":
    main()

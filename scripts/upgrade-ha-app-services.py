#!/usr/bin/env python3
"""Check or upgrade one existing HA lab on the Docker host of primary A."""
import argparse
import json
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts/ha-lab"))
from fixture import Failure, check_local_engine

SOURCE = ROOT / "internal/hapgprimary"


def run(*args, program=None):
    result = subprocess.run(["docker", *args], input=program, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, text=True, timeout=35)
    if result.returncode:
        raise Failure("Cannot verify the primary, its current writer HBA or the existing database roles.")
    return result.stdout.strip()


def upgrade(manifest, system, apply):
    server = manifest["id"]
    digest = manifest["manifestSha256"]
    scope = "sbi-ha-" + server
    if (not re.fullmatch("[a-f0-9]{32}", server) or manifest["scope"] != scope or
            manifest["state"] != "prepared" or not re.fullmatch("[a-f0-9]{64}", digest) or
            not re.fullmatch("[1-9][0-9]{0,19}", system) or int(system) >= 2**64):
        raise Failure("Expected a prepared Server manifest and a decimal PostgreSQL system ID.")
    check_local_engine()
    name = scope + "-pg-a"
    # Inspect only public identity fields. Pin all subsequent calls to the full ID.
    fmt = ('{{.Id}} {{.Name}} {{.State.Running}} {{index .Config.Labels "io.supabase-manager.ha.primary"}} '
           '{{.Path}} {{index .Args 2}} {{index .Args 3}}')
    info = run("container", "inspect", "--format", fmt, name)
    if not re.fullmatch(r"[a-f0-9]{64} /" + name + r" true [a-f0-9]{64} /bin/bash adopt " + system, info):
        raise Failure("The running primary does not match this manifest and system ID.")
    program = "\n".join((SOURCE / file).read_text() for file in ("rest.py", "quorum.py", "upgrade_apps.py"))
    status = run("container", "exec", "-i", info.split()[0], "python3", "-I", "-B", "-",
                 system, "pg-a", scope, digest, "apply" if apply else "check", program=program + "\nmain()\n")
    if status not in ("ready", "upgrade-required", "upgraded"):
        raise Failure("Upgrade result unavailable. Check status again.")
    return status


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", required=True, type=Path, help="Server manifest downloaded from Manager")
    parser.add_argument("--system-id", required=True, help="PostgreSQL system ID reported by Manager")
    parser.add_argument("--apply", action="store_true", help="commit the upgrade (default checks only)")
    args = parser.parse_args()
    try:
        print(upgrade(json.loads(args.manifest.read_text()), args.system_id, args.apply))
    except (Failure, KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError):
        sys.exit("Upgrade not confirmed. Verify primary A, quorum, manifest, upgraded writer HBA and database ownership. Recheck before retrying.")

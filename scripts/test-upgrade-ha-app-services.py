#!/usr/bin/env python3
"""Exercise legacy role migration on a disposable PostgreSQL 17 container without network access."""
import argparse
from pathlib import Path
import secrets
import sys

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts/ha-lab"))
from fixture import Docker, dependencies, inputs


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cache", type=Path, help="Pinned arm64 HA lab package cache")
    args = parser.parse_args()
    files, _ = inputs(dependencies(args.cache))
    src = ROOT / "internal/hapgprimary"
    files["tmp/test_upgrade.py"] = b"\n".join((src / name).read_bytes() for name in (
        "rest.py", "quorum.py", "upgrade_apps.py", "testdata/upgrade_apps_live.py"))
    lab = Docker("sbi-ha-" + secrets.token_hex(16))
    lab.verify()
    try:
        ident = lab.create("upgrade", r"""
apk add --quiet --no-network --no-scripts /tmp/ha/*.apk
su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U supabase_admin >/dev/null
su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=''" -l /tmp/lab.log -w start
createdb -h /tmp -U supabase_admin _supabase
python3 -I -B /tmp/test_upgrade.py
su-exec postgres pg_ctl -D /tmp/lab -m fast -w stop
""", files, offline=True)
        if lab.command("wait", ident, timeout=60) != "0":
            raise SystemExit(lab.command("logs", ident)[-800:] or "failed")
        print("Legacy metadata upgrade, replay and rollback passed.")
    finally:
        lab.cleanup()


if __name__ == "__main__":
    main()

"""Embed the checksum-pinned PG17 tenant migrations from the local Realtime image."""
import hashlib
from pathlib import Path
import subprocess
import sys

SHA256 = "ef7a93553ba87e667c4cb0aff4fe86501d496bbede41e2a555bb4a78f3b35f72"
SOURCE = "/app/lib/realtime-2.177.1/priv/repo/tenant_db_dump_17.sql"


def render(dump: bytes) -> str:
    if hashlib.sha256(dump).hexdigest() != SHA256:
        raise ValueError("Realtime 2.177.1 PG17 migration checksum mismatch")
    template = (Path(__file__).resolve().parents[1] / "deploy/ha-realtime/prepare.sql").read_text()
    marker = "DO $$ BEGIN RAISE EXCEPTION 'Render the pinned PG17 tenant dump first'; END $$;"
    if template.count(marker) != 1:
        raise ValueError("invalid preparation template")
    # Restore the caller's psql session settings automatically at commit.
    sql = dump.decode().replace("\nSET ", "\nSET LOCAL ").replace(
        "pg_catalog.set_config('search_path', '', false)", "pg_catalog.set_config('search_path', '', true)")
    return template.replace(marker, sql).replace(
        "-- Template only. Render with scripts/render-ha-realtime-prepare.py before use.",
        "-- Run once on a fresh PG17 HA database using psql as supabase_admin.")


if __name__ == "__main__":
    raw = subprocess.check_output(["docker", "run", "--rm", "--pull=never", "--network", "none",
                                   "--read-only", "--entrypoint", "/bin/cat",
                                   "supabase/realtime:v2.177.1", SOURCE], timeout=30)
    sys.stdout.write(render(raw))

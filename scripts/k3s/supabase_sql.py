"""Prepare on the build host, then verify the SQL payload entirely offline."""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

import bundle
import runtime_catalog

DIRECTORY = Path(__file__).resolve().parent / "supabase-init"
SCRIPTS = ("webhooks.sql", "jwt.sql", "_supabase.sql", "logs.sql", "pooler.sql", "realtime.sql", "roles.sql", "privileges.sql")
MANIFEST = "manifest.json"


def sources():
    return [DIRECTORY / name for name in (*SCRIPTS, MANIFEST)]


def read(directory=None):
    root = directory or DIRECTORY
    try:
        bundle.require(not root.is_symlink() and set(os.listdir(root)) == {*SCRIPTS, MANIFEST},
                       "unexpected Supabase initialization files")
        doc = json.loads(bundle.small(root / MANIFEST))
        bundle.require(isinstance(doc, dict) and set(doc) == {"ref", "sha256", "files"}
                       and isinstance(doc["ref"], str) and re.fullmatch(r"self-hosted/v\d+\.\d+\.\d+", doc["ref"])
                       and isinstance(doc["sha256"], str) and bundle.DIGEST.fullmatch(doc["sha256"])
                       and isinstance(doc["files"], dict) and set(doc["files"]) == set(SCRIPTS),
                       "invalid Supabase initialization manifest")
        release = runtime_catalog.catalog()[0]["releases"].get(doc["ref"])
        if release:
            bundle.require(release["sha256"] == doc["sha256"] and all(
                release["sql"]["volumes/db/"+k] == v for k,v in doc["files"].items()),
                "SQL differs from reviewed release")
        data = {name: bundle.small(root / name) for name in SCRIPTS}
        for name, body in data.items():
            bundle.require(hashlib.sha256(body).hexdigest() == doc["files"][name],
                           "Supabase initialization checksum mismatch for " + name)
        return data
    except OSError as exc:
        raise ValueError("missing or unsafe Supabase initialization payload; prepare supabase_sql.py first") from exc


def prepare(assets, destination):
    data = {name: base64.b64decode(assets["sql"][name], validate=True) for name in SCRIPTS}
    doc = dict(ref=assets["ref"], sha256=assets["sha256"],
               files={name: hashlib.sha256(body).hexdigest() for name, body in data.items()})
    if destination.exists() or destination.is_symlink():
        read(destination)
        bundle.require(bundle.small(destination / MANIFEST) == bundle.encode(doc),
                       "different SQL release already exists; use a clean build directory")
        return
    with tempfile.TemporaryDirectory(dir=destination.parent) as tmp:
        stage = Path(tmp) / "payload"
        stage.mkdir()
        for name, body in data.items():
            (stage / name).write_bytes(body)
        (stage / MANIFEST).write_bytes(bundle.encode(doc))
        read(stage)
        stage.rename(destination)


if __name__ == "__main__":
    root = Path(__file__).resolve().parents[2]
    assets = json.loads(subprocess.check_output(
        ["go", "run", "./apps/provisioner/cmd/official-template", "-assets", "-envoy"], cwd=root))
    bundle.require(assets["ref"] == runtime_catalog.catalog()[0]["selected"],
                   "Prepare SQL only from the reviewed release")
    import standard_envoy
    standard_envoy.prepare(assets)
    prepare(assets, DIRECTORY)
    print(assets["ref"], assets["sha256"], DIRECTORY)

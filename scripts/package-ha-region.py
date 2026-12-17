#!/usr/bin/env python3
"""Build an offline regional installer from the role installer's exact file lists."""
import argparse
import gzip
import hashlib
import io
import os
from pathlib import Path
import runpy
import sys
import tarfile
import tempfile

INSTALLER = Path(__file__).resolve().with_name("install-ha-region.py")


def bundle():
    source = INSTALLER.read_bytes()
    api = runpy.run_path(str(INSTALLER))
    files = {"scripts/" + INSTALLER.name: source}
    for role in api["ROLES"]:
        release = api["release"](role)
        for dest, (raw, _) in release.items():
            directory = {api["LIB"]: "scripts/", api["UNITS"]: "deploy/systemd/"}[dest.parent]
            if files.setdefault(directory + dest.name, raw) != raw:
                raise ValueError(f"inconsistent release input: {dest.name}")
        files[f"manifests/{role}.json"] = api["encoded"](api["hashes"](release))
    if INSTALLER.read_bytes() != source:
        raise ValueError("installer changed during packaging")
    data = io.BytesIO()
    with gzip.GzipFile(filename="", fileobj=data, mode="wb", mtime=0) as stream:
        with tarfile.open(fileobj=stream, mode="w") as archive:
            for name, raw in sorted(files.items()):
                entry = tarfile.TarInfo(name)
                entry.size = len(raw)
                entry.mode = 0o644
                archive.addfile(entry, io.BytesIO(raw))
    return data.getvalue()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True)
    path = parser.parse_args().output
    raw = bundle()
    with tempfile.NamedTemporaryFile(dir=path.parent) as f:
        f.write(raw)
        f.flush()
        os.fsync(f.fileno())
        os.link(f.name, path)
    print(hashlib.sha256(raw).hexdigest(), " ", path, sep="")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError) as exc:
        sys.exit(str(exc))

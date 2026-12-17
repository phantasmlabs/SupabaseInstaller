#!/usr/bin/env python3
"""Build a local arm64 Patroni runtime using only the verified lab cache."""
import argparse
from pathlib import Path
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent / "ha-lab"))
from fixture import DB, IMAGES, archive, check_local_engine, dependencies, inputs, seed_files


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("cache", type=Path)
    args = parser.parse_args()
    check_local_engine()
    base = subprocess.check_output(
        ["docker", "image", "inspect", "--format", "{{.Architecture}} {{.Id}}", DB],
        text=True).strip()
    if base != "arm64 " + IMAGES[DB]:
        raise SystemExit("Expected the pinned arm64 PostgreSQL image")
    files, _ = inputs(dependencies(args.cache))
    files.update(seed_files())
    files["Dockerfile"] = f"""FROM {DB}
COPY tmp/ha/ /tmp/ha/
RUN apk add --quiet --no-network --no-scripts /tmp/ha/*.apk && rm -rf /tmp/ha
COPY opt/lab/ /opt/lab/
COPY docker-entrypoint-initdb.d/ /docker-entrypoint-initdb.d/
ENV PYTHONPATH=/opt/lab PYTHONDONTWRITEBYTECODE=1
RUN python3 -c 'import patroni.dcs.etcd3, patroni.postgresql, psycopg2, psutil' && python3 -m patroni --version
""".encode()
    subprocess.run(["docker", "build", "--pull=false", "--network=none", "-q", "-"],
                   input=archive(files), check=True)


if __name__ == "__main__":
    main()

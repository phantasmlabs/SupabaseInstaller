"""Single-Docker-engine Patroni/etcd/PostgreSQL acceptance. No live project targets."""

import argparse
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from fixture import AUTH, AUTH_ID, Docker, Failure, dependencies, inputs

INSTALL = """apk add --quiet --no-network --no-scripts /tmp/ha/*.apk
export PYTHONPATH=/opt/lab PYTHONDONTWRITEBYTECODE=1
"""


def check_packages(d, pg, etcd):
    script = INSTALL + """
etcd --version
python3 -m patroni --version
python3 -c 'import patroni.dcs.etcd3, patroni.postgresql, psycopg2, psutil; print("drivers ok")'
"""
    ident = d.create("check", script, {**pg, **etcd}, offline=True)
    code = d.command("wait", ident, timeout=45)
    # This preflight contains public packages only, no credentials.
    log = subprocess.run(["docker", "logs", ident], stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                         text=True, timeout=10).stdout
    if code != "0" or not all(x in log for x in ["etcd Version: 3.6.10", "4.1.0", "drivers ok"]):
        print(log[-1600:], file=sys.stderr)
        raise Failure("isolated package validation failed")
    d.discard("check")
    print("Pinned dependencies verified offline", file=sys.stderr)


def main():
    args = argparse.ArgumentParser(description=__doc__)
    args.add_argument("--cache", required=True, type=Path, help="directory of pinned public artifacts")
    args.add_argument("--fetch", action="store_true", help="fetch missing public packages and exit")
    args.add_argument("--check", action="store_true", help="verify cached images and run an isolated driver check")
    args.add_argument("--standalone-copy", action="store_true", help="boot a fresh offline physical copy as standalone")
    args.add_argument("--seat-outage", action="store_true", help="stop primary, local voter and writer together")
    args.add_argument("--partition", action="store_true", help="also isolate the active primary from its lab network")
    args.add_argument("--report", type=Path, help="new report path")
    options = args.parse_args()
    if sum((options.fetch, options.check, bool(options.report))) > 1:
        args.error("choose just one of --fetch, --check and --report")
    if options.seat_outage and (options.partition or options.standalone_copy):
        args.error("seat outage requires its own disposable cluster")
    if (options.partition or options.standalone_copy or options.seat_outage) and not options.report:
        args.error("optional scenarios require --report")
    if not options.fetch and not options.check and not options.report:
        args.error("provide --check or --report")
    if options.report and (options.report.exists() or options.report.is_symlink() or not options.report.parent.is_dir()):
        args.error("report requires a new file in an existing directory")
    os.umask(0o077)
    pg, etcd = inputs(dependencies(options.cache, options.fetch))
    if options.fetch:
        print("Locked public packages are ready")
        return
    d = Docker("sbi-ha-" + secrets.token_hex(12), {AUTH: AUTH_ID})
    print("HA lab scope", d.name, file=sys.stderr, flush=True)
    signal.signal(signal.SIGTERM, lambda *_: (_ for _ in ()).throw(KeyboardInterrupt()))
    try:
        d.verify()
        check_packages(d, pg, etcd)
        if options.check:
            return
        from scenarios import exercise
        if options.seat_outage:
            from faults import seat_outage
            report = seat_outage(d, pg, etcd)
        else:
            report = exercise(d, pg, etcd, partition=options.partition, standalone_copy=options.standalone_copy)
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        d.cleanup()
    report["cleaned"] = True
    with options.report.open("x") as out:
        json.dump(report, out, indent=2, sort_keys=True)
        out.write("\n")
    print("HA lab completed. Verification report written.")


if __name__ == "__main__":
    try:
        main()
    except Failure as err:
        sys.exit("HA lab stopped: " + str(err))
    except (OSError, subprocess.SubprocessError, KeyboardInterrupt):
        sys.exit("HA lab stopped. Check the Docker engine and locked inputs.")

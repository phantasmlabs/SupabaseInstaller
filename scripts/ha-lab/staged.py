"""Exercise a fresh, in-process Manager + three temporary Agents on one local Docker engine."""

import argparse
from contextlib import contextmanager
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import re
import select
import signal
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(HERE))
from accept import check_packages
from fixture import Docker, Failure, dependencies, inputs
from scenarios import topology


def require(ok, message):
    if not ok:
        raise Failure(message)


def unique_fields(items):
    obj = dict(items)
    require(len(obj) == len(items), "duplicate fixture field")
    return obj


def check_manifest(server, stage, config_sha):
    """Independently check the exact, ASCII-only integer lab manifest."""
    created = server["createdAt"]
    require(re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z", created),
            "invalid server timestamp")
    expected = {"id": stage["reservationId"], "allocationId": stage["reservationId"],
                "slug": "bee", "scope": "sbi-ha-" + stage["reservationId"], "generation": 1,
                "configSha256": config_sha, "createdAt": created, "members": []}
    for node in "abc":
        ports = {"http": 5429, "session": 5430, "transaction": 5431}
        if node != "c":
            ports["writer"] = 5432
        expected["members"].append({
            "seat": node.upper(), "nodeId": node, "generation": 1,
            "initialization": "bootstrap" if node == "a" else "standby_clone", "ports": ports,
            "replicas": dict.fromkeys(("gateway", "postgrest", "auth", "storage", "functions", "supavisor"), 1),
        })
    canonical = json.dumps(expected, sort_keys=True, separators=(",", ":")).encode("ascii")
    digest = hashlib.sha256(canonical).hexdigest()
    expected.update(state="prepared", manifestSha256=digest)
    require(json.dumps(expected, sort_keys=True) == json.dumps(server, sort_keys=True),
            "unexpected prepared server manifest")
    return digest


def parse_fixture(raw, allocated=False, workspace=False):
    """Check the pipe boundary independently of the Manager's file checks."""
    try:
        data = json.loads(raw, object_pairs_hook=unique_fields)
        stage, preview = data["stage"], data["preview"]
        keys = {"stage", "preview"}
        if workspace:
            require(allocated, "workspace requires a prepared Server")
            keys.add("workspace")
        if allocated:
            keys.update(("configSha256", "server"))
            require(re.fullmatch("[a-f0-9]{64}", data["configSha256"]), "missing allocation checksum")
        valid = (set(data) == keys and stage["state"] == "staged"
                 and re.fullmatch("[a-f0-9]{32}", stage["id"])
                 and re.fullmatch("[a-f0-9]{32}", stage["reservationId"])
                 and preview["scope"] == "sbi-ha-" + stage["reservationId"]
                 and len(stage["members"]) == 3
                 and all(m["state"] == "verified" and m["nodeId"] == node and m["seat"] == node.upper()
                         and re.fullmatch("[a-f0-9]{64}", m["sha256"])
                         for m, node in zip(stage["members"], "abc"))
                 and len({m["sha256"] for m in stage["members"]}) == 3)
        require(valid, "unexpected Manager staging record")
        # Go emits UTC RFC3339Nano. Python 3.9 accepts only 3 or 6 decimal
        # places. Round down so this check never extends the lease.
        stamp = re.fullmatch(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z", stage["expiresAt"])
        require(stamp, "invalid staging expiry")
        micros = (stamp[2] or "").ljust(6, "0")[:6]
        expiry = datetime.fromisoformat(stamp[1] + "." + micros + "+00:00")
        require(0 < (expiry - datetime.now(timezone.utc)).total_seconds() <= 900, "invalid staging lease")
        # Only the fixed, generated lab topology may reach Docker. Compare JSON
        # types as well as values (e.g. true differs from 1).
        expected = topology(preview["scope"], "strict_sync", workspace=workspace)
        require(json.dumps(expected, sort_keys=True) == json.dumps(preview, sort_keys=True),
                "staged preview differs from the isolated lab topology")
        if allocated:
            stage["manifestSha256"] = check_manifest(data["server"], stage, data["configSha256"])
            stage["configSha256"] = data["configSha256"]
        if workspace:
            op = data["workspace"]
            require(set(op) == {"id", "state", "serverId", "manifestSha256", "createdAt", "updatedAt", "members"}
                    and re.fullmatch("[0-9a-f]{32}", op["id"])
                    and op["id"] not in (stage["id"], stage["reservationId"])
                    and op["serverId"] == stage["reservationId"] and op["state"] == "ready"
                    and op["manifestSha256"] == stage["manifestSha256"]
                    and len(op["members"]) == 3 and len({m["sha256"] for m in op["members"]}) == 3
                    and all(set(m) == {"seat", "nodeId", "state", "sha256"} and m["nodeId"] == seat
                            and m["seat"] == seat.upper() and m["state"] == "verified"
                            and re.fullmatch("[a-f0-9]{64}", m["sha256"])
                            for m, seat in zip(op["members"], "abc")), "invalid workspace receipt")
            stage["workspace"] = {"id": op["id"], "digests": [m["sha256"] for m in op["members"]]}
        return stage, preview
    except (ValueError, TypeError, AttributeError, KeyError, RecursionError) as exc:
        raise Failure("malformed temporary Manager fixture") from exc


def receive(proc, prefix, timeout=35):
    # One response per command. Never include raw test logs in a report.
    end = time.monotonic() + timeout
    buf = bytearray()
    while len(buf) <= 64 * 1024:
        remaining = end - time.monotonic()
        if remaining <= 0 or not select.select([proc.stdout], [], [], remaining)[0]:
            break
        chunk = os.read(proc.stdout.fileno(), 4096)
        if not chunk:
            break
        buf.extend(chunk)
        if b"\n" in buf:
            line = bytes(buf).split(b"\n", 1)[0]
            if line.startswith(prefix):
                return line[len(prefix):]
            break
    raise Failure("temporary Manager did not acknowledge " + prefix.decode("ascii"))


def confirm(proc, command, prefix, attempt):
    proc.stdin.write(command + b"\n")
    proc.stdin.flush()
    require(receive(proc, prefix) == attempt.encode("ascii"), "staging acknowledgement mismatch")


@contextmanager
def reservation(allocated=False, workspace=False):
    # Compile a test-only process. It selects its own database, loopback
    # endpoints, IDs and roots. No address, bundle or command is read from CLI.
    with tempfile.TemporaryDirectory(prefix="sbi-bootstrap-") as tmp:
        binary = Path(tmp) / "fixture.test"
        subprocess.run(["go", "test", "-c", "-buildvcs=false", "-tags=integration", "-o", str(binary),
                        "./apps/manager/internal/httpapi"], cwd=ROOT, check=True, timeout=180)
        test = "TestAllocatedBootstrapFixture" if allocated else "TestStageBootstrapFixture"
        with subprocess.Popen([str(binary), "-test.run=^" + test + "$", "-test.timeout=9m"],
                              cwd=ROOT / "apps/manager/internal/httpapi", env={**os.environ, "TMPDIR": tmp,
                              "SBI_HA_EMIT_FIXTURE": "1", "SBI_HA_EMIT_WORKSPACE": "1" if workspace else "0"}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              stderr=subprocess.DEVNULL) as proc:
            stage = None
            try:
                stage, preview = parse_fixture(receive(proc, b"SBI_HA_FIXTURE="), allocated, workspace)
                def verify():
                    confirm(proc, b"verify", b"SBI_HA_VERIFIED=", stage["id"])
                yield stage, preview, verify
            finally:
                try:
                    if stage is not None:
                        confirm(proc, b"cleanup", b"SBI_HA_RELEASED=", stage["id"])
                    proc.stdin.close()
                    require(proc.wait(timeout=25) == 0, "temporary Manager cleanup failed")
                finally:
                    if proc.poll() is None:
                        proc.stdin.close()
                        try:
                            proc.wait(timeout=20)
                        except subprocess.TimeoutExpired:
                            proc.kill()
                            proc.wait()


def check_empty(d):
    # Existence checks only. A resource discovered by label is never a
    # cleanup target. Only the creating Docker object can remove its own IDs.
    for kind in ("container", "volume", "network"):
        option = "-aq" if kind == "container" else "-q"
        require(not d.command(kind, "ls", option, "--filter", "label=" + d.label),
                "lab resources still present for " + d.name)


def exercise(pg, etcd, stage, preview, verify, dcs_tls=False, compare_retries=False):
    from scenarios import staged_bootstrap
    scope = preview["scope"]
    print("Staged bootstrap scope", scope, file=sys.stderr, flush=True)
    started = time.monotonic()
    for fault in ("seed", None):
        d = Docker(scope)
        d.verify()
        check_empty(d)
        try:
            if fault:
                check_packages(d, pg, etcd)
            verify()
            try:
                result = staged_bootstrap(d, pg, etcd, preview, fail_after=fault, dcs_tls=dcs_tls,
                                          compare_retries=compare_retries, workspace="workspace" in stage)
            except Failure as err:
                if fault != "seed" or str(err) != "injected after seed":
                    raise
                original = getattr(err, "seed_system_id", None)
                require(isinstance(original, str) and original.isdigit(), "missing seed identity")
            else:
                require(fault is None, "seed interruption was not observed")
        finally:
            d.cleanup()
            check_empty(d)
        if fault:
            print("Seed interruption cleaned. Revalidating the same attempt.", file=sys.stderr, flush=True)
    require(result["systemID"] != original, "retry reused an interrupted database")
    result["staging"] = {
        "attempt": stage["id"], "reservation": stage["reservationId"],
        "artifactSHA256": [m["sha256"] for m in stage["members"]],
        "verifiedBeforeEachStart": True, "interruptedAfterSeed": True,
        "rollbackEmpty": True, "interruptedSystemID": original,
        "elapsedMs": round((time.monotonic() - started) * 1000),
    }
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cache", type=Path, required=True)
    parser.add_argument("--allocated", action="store_true",
                        help="use the prepared server manifest after stage cleanup and Manager restart")
    parser.add_argument("--workspace", action="store_true",
                        help="use the runtime configuration read back from three temporary Agents")
    parser.add_argument("--dcs-tls", action="store_true",
                        help="require mutual TLS for etcd and exercise leader and majority loss")
    parser.add_argument("--compare-retries", action="store_true",
                        help="add a coordinated write cohort during the same seat outage")
    parser.add_argument("--report", type=Path, required=True)
    options = parser.parse_args()
    if options.workspace and (not options.allocated or options.dcs_tls):
        parser.error("--workspace requires --allocated and cannot be combined with --dcs-tls")
    if options.dcs_tls and not options.allocated:
        parser.error("--dcs-tls requires --allocated")
    if options.compare_retries and not options.dcs_tls:
        parser.error("--compare-retries requires --dcs-tls")
    out = options.report
    if out.exists() or out.is_symlink() or not out.parent.is_dir():
        parser.error("report requires a new file in an existing directory")
    os.umask(0o077)
    pg, etcd = inputs(dependencies(options.cache))
    signal.signal(signal.SIGTERM, lambda *_: (_ for _ in ()).throw(KeyboardInterrupt()))
    with reservation(options.allocated, options.workspace) as (stage, preview, verify):
        report = exercise(pg, etcd, stage, preview, verify, dcs_tls=options.dcs_tls,
                          compare_retries=options.compare_retries)
    if options.allocated:
        report["allocation"] = {"configSHA256": stage["configSha256"], "reopened": True,
                                "stageRemovedBeforeStart": True, "replayMatched": True, "released": True}
        report["server"] = {"manifestSHA256": stage["manifestSha256"], "generation": 1,
                            "reopened": True, "replayMatched": True, "verifiedBeforeEachStart": True,
                            "releaseBlockedUntilRetirement": True, "retired": True,
                            "managerKeysRestored": True, "wrongManagerKeyRejected": True,
                            "retiredEnvelopeUnavailable": True, "projectKeysSentToDocker": False}
    if options.workspace:
        report["workspace"] = {**stage["workspace"], "verifiedBeforeEachStart": True, "removed": True,
                               "agentKeysSentToDocker": False, "storage": "temporary-docker-volumes"}
    report["staging"]["released"] = True
    report["cleaned"] = True
    with out.open("x") as stream:
        json.dump(report, stream, sort_keys=True, indent=2)
        stream.write("\n")
    print("Staged bootstrap, rollback, retry and cleanup passed.")


if __name__ == "__main__":
    try:
        main()
    except Failure as err:
        sys.exit("Staged lab stopped: " + str(err))
    except (OSError, subprocess.SubprocessError, KeyboardInterrupt):
        sys.exit("Staged lab stopped. Check the temporary fixture, local Docker engine and locked inputs.")

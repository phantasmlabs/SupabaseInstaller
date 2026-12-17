#!/usr/bin/env python3
"""Run one HA job with only the enrolled local SQL and S3 routes."""
import argparse
import contextlib
import fcntl
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import signal
import ssl
import stat
import subprocess
import sys
import time

RELAY = Path(__file__).resolve().parents[1] / "deploy/ha-singleton/relay.py"
AGENT = "supabase-manager-node"
NAME = "supabase-manager-singleton"
OWNER = "org.supabase-manager.ha-singleton-launch"
SAFE = ["--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only",
        "--no-healthcheck", "--log-driver=none", "--pull=never"]
PRIVATE = [ipaddress.ip_network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")]


def check(ok, msg):
    if not ok:
        raise RuntimeError(msg)


def docker(*args):
    return subprocess.check_output(["docker", *args], timeout=30, text=True, stderr=subprocess.DEVNULL).strip()


def routes(labels, local):
    prefix = "org.supabase-manager.ha-"
    check(labels[prefix + "writer-ingress"] == "on" and labels[prefix + "s3-gate"], "gates disabled")
    gates = labels[prefix + "writer-gates"].split(",")
    a, b, c, sql, s3, limit = labels[prefix + "singleton-gates"].split(",")
    hosts = [entry.split(":")[0] for entry in gates]
    sources = [a, b, c]
    check(len(hosts) == 3 and len(set(hosts + sources)) == 6, "ambiguous routes")
    for ip in hosts + sources:
        check(any(ipaddress.ip_address(ip) in n for n in PRIVATE), "private IPv4 required")
    seat, = [i for i, h in enumerate(hosts) if h in local]
    ports = [int(sql), int(s3)]
    check(len(set(ports)) == 2 and all(1024 <= p <= 65535 and p != 5432 for p in ports)
          and 0 < int(limit) < 100000, "invalid task limits")
    return sources[seat], hosts[seat], sql, s3, limit


def installed():
    fmt = "{{.Id}} {{.State.Running}} {{.HostConfig.NetworkMode}} {{json .Config.Labels}}"
    agent, status, network, labels = docker("inspect", "--type=container", "--format", fmt, AGENT).split(" ", 3)
    check(status == "true" and network == "host", "running local Agent required")
    addresses = json.loads(subprocess.check_output(["ip", "-j", "-4", "addr", "show"], timeout=5))
    return agent, routes(json.loads(labels), {ip["local"] for dev in addresses for ip in dev["addr_info"]})


def running(cid):
    return docker("inspect", "--format", "{{.State.Running}}", cid) == "true"


def recover(previous):
    # Hold the host lock across discovery, cleanup, and the next launch.
    # Never remove by container name, or infer ownership from a name alone.
    rows = docker("container", "ls", "--all", "--no-trunc", "--filter",
                  "name=^/" + NAME + "-(task|front|back)$", "--format", "{{.ID}} {{.Names}}")
    ids = {}
    for row in rows.splitlines():
        cid, name = row.split()
        role = name.removeprefix(NAME + "-")
        check(previous and re.fullmatch("[a-f0-9]{64}", cid) and role in ("task", "front", "back")
              and name == NAME + "-" + role and role not in ids, "unrecognized existing singleton")
        fmt = '{{.Name}} {{index .Config.Labels "' + OWNER + '"}}'
        check(docker("container", "inspect", "--format", fmt, cid) == "/" + name + " " + previous,
              "existing singleton belongs to another launch")
        ids[role] = cid
    for role in ("task", "front", "back"):
        if role in ids:
            docker("rm", "-f", "-v", ids[role])
    if previous:
        volume = NAME + "-" + previous
        found = docker("volume", "ls", "--filter", "name=^" + volume + "$", "--format", "{{.Name}}")
        if found:
            fmt = '{{index .Labels "' + OWNER + '"}}'
            check(found == volume and docker("volume", "inspect", "--format", fmt, volume) == previous,
                  "relay volume belongs to another launch")
            docker("volume", "rm", volume)


@contextlib.contextmanager
def ownership(directory):
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        st = os.fstat(fd)
        check(st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700, "unsafe singleton state directory")
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise RuntimeError("another local singleton supervisor is active") from exc
        # An empty marker with a random filename survives SIGKILL and power
        # loss without depending on a partially written container-ID list.
        entries = os.listdir(fd)
        check(not entries or len(entries) == 1 and re.fullmatch("[a-f0-9]{32}", entries[0]),
              "invalid singleton launch record")
        recover(entries[0] if entries else None)
        if entries:
            os.unlink(entries[0], dir_fd=fd)
            os.fsync(fd)
        token = secrets.token_hex(16)
        os.close(os.open(token, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600, dir_fd=fd))
        os.fsync(fd)
        yield token
        # On exceptional exit leave the marker for the next supervisor.
        os.unlink(token, dir_fd=fd)
        os.fsync(fd)
    finally:
        os.close(fd)


class AlreadyClaimed(Exception):
    pass


def relay_ready(cid, role):
    if not running(cid):
        if role == "back" and docker("inspect", "--format", "{{.State.ExitCode}}", cid) == "77":
            raise AlreadyClaimed()
        raise RuntimeError("relay exited before authorization")
    try:
        return docker("exec", cid, "python3", "-I", "-B", "-c",
                      f"import os; print(os.path.exists('/relay/{role}.ready'))") == "True"
    except subprocess.CalledProcessError as exc:
        if role == "back" and docker("inspect", "--format", "{{.State.ExitCode}}", cid) == "77":
            raise AlreadyClaimed() from exc
        raise RuntimeError("relay unavailable or local writer denied startup") from exc


def launch(args, agent, route, token=None):
    source, host, sql, s3, limit = route
    token = token or secrets.token_hex(16)
    label = OWNER + "=" + token
    schedule = getattr(args, "schedule", None)
    check(not schedule or int(limit) >= 2, "reserve one extra SQL slot for the scheduler")
    network, = json.loads(docker("network", "inspect", args.bridge))
    check(network["Driver"] == "bridge" and network["Name"] != "bridge"
          and any(ipaddress.ip_address(source) in ipaddress.ip_network(c["Subnet"])
                  for c in network["IPAM"]["Config"]), "dedicated local bridge required")
    with contextlib.ExitStack() as stack:
        def create(role, *opts):
            cid = docker("create", "--name", NAME + "-" + role, "--label", label, *SAFE, *opts)
            check(re.fullmatch("[a-f0-9]{64}", cid), "invalid container id")
            stack.callback(docker, "rm", "-f", "-v", cid)
            if role == "task":
                check(all(running(c) for c in [agent, *peers]), "lost authorization before launch")
            docker("start", cid)
            return cid

        volume = NAME + "-" + token
        check(docker("volume", "create", "--label", label, volume) == volume, "cannot allocate relay volume")
        stack.callback(docker, "volume", "rm", volume)
        code = RELAY.read_text()
        peers = []
        for role in ("back", "front"):
            opts = ["--network", network["Id"], "--ip", source] if role == "back" else [
                "--network", "none", "--add-host", args.pg_name + ":127.0.0.1",
                "--add-host", args.s3_name + ":127.0.0.1"]
            payload, params = code, list(route)
            if schedule and role == "back":
                opts.extend(["--mount", f"type=bind,src={args.scheduler_file},dst=/scheduler.json,readonly",
                             "--mount", f"type=bind,src={args.pg_ca},dst=/scheduler-ca.crt,readonly"])
                payload = RELAY.with_name("guard.py").read_text() + "\n" + code
                params.extend([args.pg_name, schedule, args.run_id or ""])
            cid = create(role, *opts, "--user=0:0", "--mount", "type=volume,src=" + volume + ",dst=/relay,volume-nocopy",
                         "--entrypoint", "python3", args.relay_image, "-I", "-B", "-c", payload, role, *params)
            peers.append(cid)
            deadline = time.monotonic() + 12
            while not relay_ready(cid, role):
                if schedule and role == "back":
                    check(running(agent), "agent changed while waiting for writer")
                    time.sleep(1)
                else:
                    check(time.monotonic() < deadline, "relay startup timed out")
                    time.sleep(.2)
        check(running(agent), "agent changed during startup")
        # No relay volume, Docker socket, default route or other network
        # attachments are inherited by the job.
        task = create("task", "--user=10001:10001", "--network", "container:" + peers[1],
                      "--tmpfs", "/tmp:rw,nosuid,nodev,noexec,size=64m", "--env-file", str(args.env_file),
                      "-e", "PGHOST=" + args.pg_name, "-e", "PGHOSTADDR=127.0.0.1", "-e", "PGPORT=" + sql,
                      "-e", "PGSSLMODE=verify-full", "-e", "HA_STORAGE_S3_ENDPOINT=https://" + args.s3_name + ":" + s3,
                      *(["-e", "HA_JOB_NAME=" + schedule, "-e", "HA_JOB_RUN_ID=" + (args.run_id or "")]
                        if schedule else []), args.task_image)
        while running(task):
            check(all(running(cid) for cid in [agent, *peers]), "agent or relay stopped")
            time.sleep(1)
        status = int(docker("wait", task))
        if schedule:
            check(all(running(cid) for cid in [agent, *peers]), "ownership lost during task")
        return status


def check_scheduler(path, ca):
    def unique(pairs):
        obj = dict(pairs)
        check(len(obj) == len(pairs), "duplicate scheduler credential")
        return obj
    check(path.stat().st_size <= 65536, "scheduler credentials too large")
    creds = json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=unique)
    check(isinstance(creds, dict) and set(creds) == {"database", "user", "password"} and
          all(isinstance(v, str) and v.strip() and "\x00" not in v for v in creds.values()),
          "invalid scheduler credentials")
    ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(ca))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for arg in ("bridge", "relay-image", "task-image", "pg-name", "s3-name"):
        parser.add_argument("--" + arg, required=True)
    parser.add_argument("--env-file", required=True, type=Path)
    parser.add_argument("--schedule", help="follow the writable seat for this service")
    parser.add_argument("--check", action="store_true", help="validate scheduler files without contacting Docker")
    parser.add_argument("--run-id", help="one-shot identity shared by all seats, requires strict sync")
    parser.add_argument("--scheduler-file", type=Path, help="private JSON file with scheduler credentials")
    parser.add_argument("--pg-ca", type=Path, help="project PostgreSQL CA certificate")
    args = parser.parse_args()
    check(not (args.check or args.run_id is not None or args.scheduler_file or args.pg_ca) or args.schedule,
          "schedule required")
    if args.schedule is not None:
        check(args.scheduler_file and args.pg_ca, "scheduler credentials and PostgreSQL CA required")
        for value in [args.schedule, args.run_id] if args.run_id is not None else [args.schedule]:
            check(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,95}", value), "invalid schedule or run ID")
        for path in (args.scheduler_file, args.pg_ca):
            check(path.is_absolute() and not any(c in str(path) for c in ', "\n\r') and
                  path.resolve(strict=True) == path and stat.S_ISREG(path.lstat().st_mode),
                  "absolute regular scheduler files required")
        private = args.scheduler_file.stat()
        check(private.st_nlink == 1 and stat.S_IMODE(private.st_mode) == 0o600 and private.st_uid == os.geteuid()
              and not args.scheduler_file.samefile(args.env_file), "separate private scheduler credentials required")
        check_scheduler(args.scheduler_file, args.pg_ca)
    for image in (args.relay_image, args.task_image):
        check(re.fullmatch(r"sha256:[0-9a-f]{64}", image), "use local image IDs")
    for name in (args.pg_name, args.s3_name):
        check(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9.-]{0,251}", name), "invalid TLS host")
    check(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]*", args.bridge), "invalid bridge")
    st = args.env_file.lstat()
    check(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and stat.S_IMODE(st.st_mode) == 0o600
          and st.st_uid == os.geteuid(), "task env file must be owned by caller and mode 0600")
    if args.check:
        check("\x00" not in args.env_file.read_text(encoding="utf-8"), "invalid task environment")
        return 0
    endpoint = os.getenv("DOCKER_HOST")
    if not endpoint or os.getenv("DOCKER_CONTEXT"):
        endpoint = docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
    check(endpoint.startswith("unix:///"), "local engine required")
    root = Path("/var/lib") if os.geteuid() == 0 else Path.home() / ".local/state"
    with ownership(root / "supabase-manager/ha-singleton") as token:
        status = launch(args, *installed(), token=token)
    if not args.schedule:
        return status
    if args.run_id:
        return 0 if status == 0 else 78
    # A long-running service should be restarted under fresh authorization.
    return 75


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
    try:
        sys.exit(main())
    except AlreadyClaimed:
        print("Run already claimed. No task started. Verify the prior outcome.", file=sys.stderr)
        sys.exit(77)
    except (OSError, KeyError, ValueError, RuntimeError, subprocess.SubprocessError) as err:
        print(str(err) if isinstance(err, RuntimeError) else "Cannot verify or run isolated task", file=sys.stderr)
        sys.exit(1)

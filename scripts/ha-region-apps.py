#!/usr/bin/python3 -I
"""Deploy a pinned, private application release for a recovered PostgreSQL/S3 pair."""
import argparse
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
from urllib.parse import parse_qs, urlsplit

LABEL = "io.supabase-installer.region-apps"
SHA = r"[0-9a-f]{64}"
IDENTITY = ("projectId", "systemId", "attempt", "plan", "fence", "manifest", "destination",
            "origin", "signingSHA256", "pgsodiumSHA256", "catalog", "objects")
ROLES = {"rest": ("PGRST_DB_URI", "PGRST_JWT_SECRET", "authenticator"),
         "auth": ("GOTRUE_DB_DATABASE_URL", "GOTRUE_JWT_SECRET", "supabase_auth_admin"),
         "storage": ("DATABASE_URL", "AUTH_JWT_SECRET", "supabase_storage_admin")}


def require(value):
    if not value:
        raise ValueError("inconsistent release or live state")


def digest(value):
    if not isinstance(value, bytes):
        value = json.dumps(value, sort_keys=True, separators=(",", ":")).encode()
    return hashlib.sha256(value).hexdigest()


def unique(pairs):
    require(len(pairs) == len(dict(pairs)))
    return dict(pairs)


def parse(raw):
    return json.loads(raw, object_pairs_hook=unique)


def safe(path, directory=False):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and st.st_uid == os.geteuid()
            and st.st_mode == ((stat.S_IFDIR | 0o700) if directory else (stat.S_IFREG | 0o600)))
    if not directory:
        require(st.st_nlink == 1 and st.st_size <= 2**20)
        return path.read_bytes()


def docker(context, *args, body=None):
    proc = subprocess.run(["docker", "--context", context, *args], input=body or b"", check=True,
                          timeout=150, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          env={"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": os.environ["HOME"],
                               "COMPOSE_DISABLE_ENV_FILE": "1", "LC_ALL": "C"})
    return proc.stdout.decode().strip()


def identity_valid(req):
    return (re.fullmatch("[1-9][0-9]{0,19}", req["systemId"]) and
            re.fullmatch("[a-zA-Z0-9_-]{1,128}", req["projectId"]) and
            re.fullmatch("[a-f0-9]{32}", req["challenge"]) and
            type(req["objects"]) is int and req["objects"] >= 0)


def check_storage_env(env):
    allowed = {"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_EC2_METADATA_DISABLED",
               "AWS_REGION", "AWS_DEFAULT_REGION"}
    require(env.get("AWS_ACCESS_KEY_ID") and env.get("AWS_SECRET_ACCESS_KEY")
            and env.get("AWS_EC2_METADATA_DISABLED") == "true"
            and all(not key.startswith("AWS_") or key in allowed for key in env))


def release(cfg, req):
    primary = req.get("primary", "A")
    epoch = req.get("writerEpoch", "0")
    require((primary == "A" and epoch == "0") or
            (primary in ("B", "C") and cfg["rebuild"].get("autoFailover") is True
             and re.fullmatch("[1-9][0-9]{0,19}", epoch)))
    ident = {k: req[k] for k in IDENTITY}
    db, s3 = cfg["rebuild"], cfg["s3"]
    require(identity_valid(req) and req["direction"] == "region" and cfg["plan"] == req["plan"]
            and all(re.fullmatch(SHA, req[k]) for k in ("plan", "manifest", "destination",
                    "signingSHA256", "pgsodiumSHA256", "catalog"))
            and re.fullmatch("[a-f0-9]{32}", req["attempt"]) and re.fullmatch("[A-Za-z0-9_-]{1,128}", req["fence"])
            and all(db[k] == req[k] for k in ("projectId", "systemId", "pgsodiumSHA256", "destination"))
            and digest(s3) == req["destination"] and s3["endpoint"].startswith("https://")
            and re.fullmatch("[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}", cfg["context"])
            and re.fullmatch("[a-z][a-z0-9-]{0,32}", db["prefix"]))
    raw = safe(Path(cfg["release"]))
    require(digest(raw) == cfg["releaseSHA256"])
    services = parse(raw)
    require({"gateway", "rest", "storage"} <= set(services) <= {"gateway", "rest", "storage", "functions", "auth"})
    ip, port = cfg["target"].split(":")
    address = ipaddress.IPv4Address(ip)
    require(address.is_private and not address.is_unspecified and not address.is_multicast
            and re.fullmatch("[1-9][0-9]{0,4}", port) and int(port) <= 65535)
    binding = digest([cfg, ident])
    project = "sbi-" + req["attempt"]
    for name, service in services.items():
        require(set(service) <= {"image", "environment", "command", "healthcheck", "volumes", "entrypoint", "user"}
                and re.fullmatch(r"[a-z0-9._:/-]+@sha256:" + SHA, service["image"])
                and service["healthcheck"]["test"][0] in ("CMD", "CMD-SHELL")
                and not service["healthcheck"].get("disable"))
        for mount in service.get("volumes", []):
            require(set(mount) == {"type", "source", "target", "read_only"} and mount["type"] == "bind"
                    and mount["read_only"] is True and mount["source"].startswith("/etc/supabase-recovery/")
                    and ".." not in Path(mount["source"]).parts and mount["target"].startswith("/tls/"))
            mount["bind"] = {"create_host_path": False}
        env = service["environment"]
        require(isinstance(env, dict) and all(isinstance(v, str) for v in env.values()))
        if name in ROLES:
            key, jwt, role = ROLES[name]
            uri = urlsplit(env[key])
            params = parse_qs(uri.query, strict_parsing=True, keep_blank_values=True)
            require(uri.scheme in ("postgres", "postgresql") and uri.username == role and uri.password
                    and uri.hostname == db["prefix"] + "-a" and uri.port == 5432 and uri.path == "/postgres"
                    and not uri.fragment and set(params) <= {"sslmode", "sslrootcert", "sslcert", "sslkey", "connect_timeout"}
                    and params["sslmode"] == ["verify-full"] and digest(env[jwt].encode()) == req["signingSHA256"])
            if primary != "A":
                # Preserve the original, pinned role, password, TLS policy and database.
                host = db["prefix"] + "-" + primary.lower()
                env[key] = uri._replace(netloc=uri.netloc.rsplit("@", 1)[0] + "@" + host + ":5432").geturl()
            mounts = {m["target"] for m in service.get("volumes", [])}
            for key in ("sslrootcert", "sslcert", "sslkey"):
                require(len(params[key]) == 1 and params[key][0] in mounts)
        if name == "storage":
            check_storage_env(env)
            require(env["STORAGE_BACKEND"] == "s3" and env["GLOBAL_S3_ENDPOINT"] == s3["endpoint"]
                    and env["GLOBAL_S3_BUCKET"] == s3["bucket"] and env["TENANT_ID"] == s3["tenant"]
                    and env["REGION"] == s3["region"])
        if name == "auth":
            require(env["API_EXTERNAL_URL"] == req["origin"])
        if name == "functions":
            require(digest(env["HA_EDGE_JWT_SECRET"].encode()) == req["signingSHA256"])
        service.update(labels={LABEL: binding}, restart="no", networks=["edge"] if name == "gateway" else
                       ["database", "edge"] if name in ROLES else ["edge"], cap_drop=["ALL"],
                       security_opt=["no-new-privileges:true"])
    services["gateway"]["ports"] = [cfg["target"] + ":8000"]
    networks = {key: {"external": True, "name": cfg[key + "Network"]} for key in ("database", "edge")}
    body = json.dumps(dict(services=services, networks=networks)).replace("$", "$$").encode()
    return project, binding, services, body


def database(call, cfg, req, ready=True):
    db = cfg["rebuild"]
    seat = req.get("primary", "A")
    ctx = db["contexts"][seat]
    identity = {k: req[k] for k in ("projectId", "systemId", "destination", "objects", "catalog", "attempt",
                                     "fence", "pgsodiumSHA256")}
    identity["manifestSHA256"] = req["manifest"]
    obj = parse(call(ctx, "container", "inspect", db["prefix"] + "-" + seat.lower()))[0]
    require(obj["Config"]["Labels"]["io.supabase-installer.rebuild"] == digest([db, identity]) + seat
            and obj["State"]["Running"] and obj["Image"] == db["image"] and re.fullmatch(SHA, obj["Id"]))
    sql = ("SELECT system_identifier,pg_is_in_recovery(),EXISTS (SELECT FROM pg_stat_activity a "
           "JOIN pg_stat_ssl s USING(pid) WHERE a.usename='authenticator' AND a.datname='postgres' "
           "AND s.ssl AND s.client_dn IS NOT NULL) FROM pg_control_system()")
    result = call(ctx, "exec", "--user", "postgres", obj["Id"], "psql", "-XqAtw", "-h", "/tmp",
                  "-U", "supabase_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", sql)
    require(result == req["systemId"] + "|f|t" or not ready and result == req["systemId"] + "|f|f")


def run(action, cfg, req, call=docker):
    require(action in ("start", "inspect", "stop", "rebind"))
    project, binding, services, body = release(cfg, req)
    context = cfg["context"]
    directory = Path(cfg["state"])
    safe(directory, True)
    fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        marker = directory / "owner"
        stopped = directory / "stopped"
        if not os.path.lexists(marker):
            require(action != "inspect" and not any(directory.iterdir()))
            with marker.open("xb") as f:
                os.fchmod(f.fileno(), 0o600)
                f.write(binding.encode())
                f.flush()
                os.fsync(f.fileno())
            os.fsync(fd)
        require(safe(marker) == binding.encode())
        if action == "stop":
            stopped.touch(mode=0o600, exist_ok=True)
            os.fsync(fd)
        else:
            require(not os.path.lexists(stopped))
            for name, expected in (("databaseNetwork", cfg["rebuild"]["network"]), ("edgeNetwork", cfg["edgeId"])):
                obj = parse(call(context, "network", "inspect", cfg[name]))[0]
                require(obj["Id"] == expected and obj["Name"] == cfg[name]
                        and (name != "databaseNetwork" or obj["Internal"] is True))
            require(cfg["edgeId"] != cfg["rebuild"]["network"])

        def inventory(ready=False):
            ids = call(context, "container", "ls", "--all", "--no-trunc", "--filter",
                       "label=com.docker.compose.project=" + project, "--format", "{{.ID}}").splitlines()
            found = {}
            for cid in ids:
                require(re.fullmatch(SHA, cid))
                row = parse(call(context, "container", "inspect", cid))[0]
                labels = row["Config"]["Labels"]
                name = labels["com.docker.compose.service"]
                require(labels[LABEL] == binding and name in services and name not in found and row["Id"] == cid)
                if ready:
                    spec = services[name]
                    image = call(context, "image", "inspect", "--format", "{{.Id}}", spec["image"])
                    env = dict(line.split("=", 1) for line in row["Config"]["Env"])
                    if name == "storage":
                        check_storage_env(env)
                    networks = {x["NetworkID"] for x in row["NetworkSettings"]["Networks"].values()}
                    expected = {cfg["edgeId"]}
                    if name in ROLES:
                        expected.add(cfg["rebuild"]["network"])
                    require(image == row["Image"] and all(env.get(k) == v for k, v in spec["environment"].items())
                            and networks == expected and row["State"]["Running"]
                            and row["State"]["Health"]["Status"] == "healthy")
                    ports = row["HostConfig"]["PortBindings"] or {}
                    ip, port = cfg["target"].split(":")
                    require(ports == ({"8000/tcp": [{"HostIp": ip, "HostPort": port}]} if name == "gateway" else {}))
                found[name] = (cid, row["State"]["Running"])
            if ready:
                require(found.keys() == services.keys())
            return found

        if action == "stop":
            for cid, active in inventory().values():
                if active:
                    call(context, "stop", "--timeout", "30", cid)
            require(not any(active for _, active in inventory().values()))
        else:
            writer = directory / "promoted"
            next_writer = (req.get("primary", "A") + "/" + req.get("writerEpoch", "0")).encode()
            if os.path.lexists(writer):
                require(safe(writer) == next_writer)
            elif action == "rebind":
                require(req["primary"] in ("B", "C") and req["operation"] == "active")
                database(call, cfg, req, False)
                with writer.open("xb") as out:
                    os.fchmod(out.fileno(), 0o600)
                    out.write(next_writer)
                    out.flush()
                    os.fsync(out.fileno())
                os.fsync(fd)
            else:
                require(next_writer == b"A/0")
            if action in ("start", "rebind"):
                inventory()
                database(call, cfg, req, False)
                call(context, "compose", "--project-name", project, "--file", "-", "up", "--detach",
                     "--no-build", "--pull", "never", *(["--no-recreate"] if action == "start" else []), "--wait", "--wait-timeout", "120", body=body)
            inventory(True)
            database(call, cfg, req)
        return {**{k: req[k] for k in (*IDENTITY, "clone", "challenge", "operation", "seal")},
                "primary": req.get("primary", "A"), "writerEpoch": req.get("writerEpoch", "0"),
                "phase": "stopped" if action == "stop" else "running", "verified": True}
    finally:
        os.close(fd)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("start", "inspect", "stop", "rebind"))
    parser.add_argument("--config", required=True, type=Path)
    args = parser.parse_args()
    os.umask(0o077)
    raw = sys.stdin.buffer.read(65537)
    require(len(raw) <= 65536)
    print(json.dumps(run(args.action, parse(safe(args.config)), parse(raw))))


if __name__ == "__main__":
    try:
        main()
    except Exception:
        sys.exit("Regional app state unconfirmed. Keep the target isolated and check the pinned release.")

#!/usr/bin/env python3
"""Coordinate a fenced, resumable Supabase migration with a site-specific traffic adapter."""
import argparse
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import tempfile
from urllib.parse import urlsplit

HERE = Path(__file__).resolve().parent
SHA = r"[0-9a-f]{64}"


class Blocked(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise Blocked(reason)


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs), "duplicate JSON field")
    return result


def parse(data):
    obj = json.loads(data, object_pairs_hook=unique)
    require(isinstance(obj, dict), "expected a JSON object")
    return obj


def sha(data):
    return hashlib.sha256(data).hexdigest()


def canonical(obj):
    return json.dumps(obj, sort_keys=True, separators=(",", ":")).encode()


def read(path, executable=False):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and stat.S_ISREG(st.st_mode)
            and st.st_uid in (0, os.geteuid()) and not st.st_mode & 0o022 and st.st_nlink == 1
            and (not executable or os.access(path, os.X_OK)), "unsafe plan, receipt or adapter")
    return path.read_bytes()


def save(directory, state):
    with tempfile.NamedTemporaryFile(dir=directory, delete=False) as out:
        out.write(canonical(state))
        out.flush()
        os.fsync(out.fileno())
    os.replace(out.name, directory / "cutover.json")
    fd = os.open(directory, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def invoke(command, payload=None):
    result = subprocess.run(command, input=canonical(payload) if payload else b"", stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, check=True, timeout=600 if payload else 172800)
    require(len(result.stdout) <= 65536, "oversize receipt")
    return parse(result.stdout)


def prepare(opts):
    cfg = parse(read(opts.plan))
    identity = {k: cfg[k] for k in ("projectId", "systemId", "direction", "origin", "signingSHA256", "pgsodiumSHA256")}
    origin = urlsplit(cfg["origin"])
    regional = cfg["direction"] == "region"
    extra = {"recovery", "manifestSHA256", "destination"} if regional else {"storage", "serviceFile", "service", "binDir"}
    require(set(cfg) == set(identity) | extra
            and cfg["projectId"] == opts.confirm and re.fullmatch(r"[A-Za-z0-9_-]{1,128}", cfg["projectId"])
            and re.fullmatch(r"[1-9][0-9]{0,19}", cfg["systemId"]) and int(cfg["systemId"]) < 1 << 64
            and cfg["direction"] in ("to-cluster", "to-standalone", "region")
            and origin.hostname and not origin.username and not origin.password
            and cfg["origin"] == "https://" + origin.netloc and "@" not in origin.netloc
            and all(re.fullmatch(SHA, cfg[k]) for k in ("signingSHA256", "pgsodiumSHA256")),
            "check project confirmation, identity and migration plan")
    if regional:
        target = Path(cfg["recovery"])
        receipt = parse(read(target / "isolated.json"))
        require(receipt["phase"] == "isolated" and all(receipt[k] == cfg[k] for k in
                ("projectId", "systemId", "manifestSHA256", "destination"))
                and all(re.fullmatch(SHA, receipt[k]) for k in ("manifestSHA256", "destination", "catalog"))
                and type(receipt["objects"]) is int and receipt["objects"] >= 0
                and (target / "pgdata").is_dir() and not (target / "pgdata").is_symlink(),
                "regional recovery receipt mismatch")
        identity.update({k: receipt[k] for k in ("destination", "catalog", "objects")})
        return cfg, identity, {"config": sha(canonical(cfg)), "adapter": sha(read(opts.adapter, True)),
                               "receipt": sha(canonical(receipt))}
    require(re.fullmatch(r"[A-Za-z0-9_-]{1,63}", cfg["service"]) and Path(cfg["binDir"]).is_absolute(),
            "invalid replication service or binary path")
    storage = None
    if cfg["storage"] is not None:
        storage = parse(read(Path(cfg["storage"])))
        kinds = ["file", "s3"] if cfg["direction"] == "to-cluster" else ["s3", "file"]
        require([storage[k]["kind"] for k in ("source", "target")] == kinds and
                all(storage[k] == cfg[k] for k in ("projectId", "systemId")), "Storage identity mismatch")
    pins = {"config": sha(canonical(cfg)), "storage": sha(canonical(storage)) if storage else None,
            "adapter": sha(read(opts.adapter, True)), "service": sha(read(Path(cfg["serviceFile"])))}
    return cfg, identity, pins


class Cutover:
    def prepare(self):
        return prepare(self.opts)

    def __init__(self, opts, state, call):
        self.opts, self.directory, self.state, self.call = opts, opts.state, state, call
        self.cfg, self.identity, pins = self.prepare()
        if state:
            require(state["pins"] == pins, "plan, service or adapter changed")
            require(state["phase"] in ("isolate", "precopy", "drain", "seal", "copy", "start", "ready",
                                        "handoff", "switch", "verify", "active", "aborting", "aborted", "fence")
                    and re.fullmatch("[0-9a-f]{32}", state["attempt"]), "invalid attempt checkpoint")
            if "clone" in state:
                require(re.fullmatch("clone-[0-9a-f]{24}", state["clone"]), "invalid clone location")
        else:
            require(opts.action == "stage" and not any(opts.state.iterdir()), "stage into a new empty directory")
            state.update(pins=pins, attempt=secrets.token_hex(16))
            if self.cfg["direction"] == "region":
                self.advance("fence", manifest=self.cfg["manifestSHA256"])
            else:
                self.advance("isolate")

    def advance(self, phase, **fields):
        self.state.update(phase=phase, **fields)
        save(self.directory, self.state)

    def site(self, action, **expected):
        s = self.state
        request = dict(self.identity, attempt=s["attempt"], action=action,
                       nonce=secrets.token_hex(16), plan=s["pins"]["config"],
                       fence=s.get("fence"), manifest=s.get("manifest"), seal=s.get("seal"),
                       clone=str(self.directory / s["clone"]) if "clone" in s else self.cfg.get("recovery"))
        require(sha(read(self.opts.adapter, True)) == s["pins"]["adapter"], "adapter changed")
        result = self.call([str(self.opts.adapter)], request)
        checks = {**self.identity, **expected, **{k: request[k] for k in ("attempt", "nonce", "action", "plan")}}
        if self.cfg["direction"] == "region":
            checks.update(externalFence=True, oldRegionDenied=True, credentialsVerified=True, manifest=s["manifest"])
        if "fence" in s:
            checks["fence"] = s["fence"]
        require(all(result.get(k) == v and type(result[k]) is type(v) for k, v in checks.items()),
                "site returned inconsistent evidence for " + action)
        return result

    def guard(self, ready=False):
        checks = dict(source="fenced", target="isolated", route="closed", drained=True)
        if ready:
            checks.update(manifest=self.state["manifest"], verified=True, caughtUp=True)
        self.site("inspect", **checks)

    def storage(self, action):
        directory = self.directory / "storage"
        if action == "precopy":
            directory.mkdir(mode=0o700, exist_ok=True)
        path = Path(self.cfg["storage"])
        require(sha(canonical(parse(read(path)))) == self.state["pins"]["storage"], "Storage plan changed")
        cmd = [sys.executable, "-I", "-B", str(HERE / "migrate-ha-storage.py"), action,
               "--config", str(path), "--state", str(directory)]
        if action != "status":
            cmd.append("--target-isolated")
        if action in ("seal", "handoff"):
            cmd.append("--writers-drained")
        if action == "handoff":
            cmd.extend(["--postgres-receipt", str(self.directory / self.state["clone"] / "migration.json")])
        result = self.call(cmd)
        require(result["plan"] == self.state["pins"]["storage"], "Storage plan mismatch")
        return result

    def copy(self):
        s, cfg = self.state, self.cfg
        clone = self.directory / s["clone"]
        if clone.exists() and not (clone / "migration.json").exists():
            # An interrupted basebackup is quarantined. Never overwrite or start it.
            self.advance("copy", clone="clone-" + secrets.token_hex(12))
            clone = self.directory / s["clone"]
        if not clone.exists():
            cmd = [sys.executable, "-I", "-B", str(HERE / "migrate-ha-postgres.py"),
                   "--direction", cfg["direction"], "--project-id", cfg["projectId"], "--system-id", cfg["systemId"],
                   "--service-file", cfg["serviceFile"], "--service", cfg["service"], "--bin-dir", cfg["binDir"],
                   "--output", str(clone), "--writers-drained", "--target-isolated"]
            if cfg["storage"]:
                cmd.extend(["--storage-state", str(self.directory / "storage")])
            self.call(cmd)
        pg = parse(read(clone / "migration.json"))
        expected = {k: cfg[k] for k in ("projectId", "systemId", "direction")}
        expected.update(phase="isolated", pgMajor=17, sourceServiceSHA256=s["pins"]["service"],
                        storagePlan=s["pins"]["storage"], storageSeal=s["seal"])
        require(all(pg.get(k) == v for k, v in expected.items()) and re.fullmatch(SHA, pg["manifestSHA256"]),
                "wrong database clone")
        with (clone / "pgdata" / "backup_manifest").open("rb") as stream:
            digest = hashlib.sha256()
            while block := stream.read(1 << 20):
                digest.update(block)
        require(digest.hexdigest() == pg["manifestSHA256"], "database manifest changed")
        self.advance("start", manifest=pg["manifestSHA256"])

    def run(self):
        s, action, storage = self.state, self.opts.action, self.cfg.get("storage")
        if action == "abort":
            require(s["phase"] not in ("handoff", "switch", "verify", "active"), "past handoff, use forward recovery")
            if s["phase"] != "aborted":
                self.advance("aborting")
                if storage and s.get("seal"):
                    # Revoke a sealed object's eligibility for handoff before reopening the source.
                    # A lost cancellation response is recoverable from the durable journal.
                    result = self.storage("status")
                    if result["phase"] == "sealed" and result["seal"] == s["seal"]:
                        result = self.storage("cancel")
                    require(result["phase"] == "cancelled" and result["seal"] == s["seal"],
                            "object cancellation not confirmed")
                if self.cfg["direction"] == "region":
                    self.site("abort", source="fenced", target="isolated", route="closed", discarded=True)
                else:
                    self.site("abort", source="active", target="isolated", route="source", discarded=True)
                self.advance("aborted")
            return
        require(s["phase"] not in ("aborting", "aborted"), "attempt cancelled")
        if action == "commit":
            require(s["phase"] in ("ready", "handoff", "switch", "verify", "active"), "complete staging first")
        else:
            require(s["phase"] not in ("handoff", "switch", "verify", "active"), "resume with commit")
        if s["phase"] == "fence":
            result = self.site("fence", source="fenced", target="isolated", route="closed", drained=True)
            require(re.fullmatch(r"[A-Za-z0-9_-]{1,128}", result["fence"]), "missing regional fence")
            self.advance("start", fence=result["fence"])
        if s["phase"] == "isolate":
            self.site("isolate", source="active", target="isolated", route="source")
            self.advance("precopy")
        if s["phase"] == "precopy":
            self.site("inspect", source="active", target="isolated", route="source")
            if storage:
                require(self.storage("precopy")["phase"] == "copying", "precopy failed")
            self.advance("drain")
        if s["phase"] == "drain":
            result = self.site("drain", source="fenced", target="isolated", route="closed", drained=True)
            require(re.fullmatch(r"[A-Za-z0-9_-]{1,128}", result["fence"]), "missing source fence")
            self.advance("seal", fence=result["fence"])
        if s["phase"] == "seal":
            self.guard()
            seal = None
            if storage:
                result = self.storage("seal")
                require(result["phase"] == "sealed" and re.fullmatch(SHA, result["seal"]), "not sealed")
                seal = result["seal"]
            self.advance("copy", seal=seal, clone="clone-" + secrets.token_hex(12))
        if s["phase"] == "copy":
            self.guard()
            self.copy()
        if s["phase"] == "start":
            self.guard()
            self.site("start", source="fenced", target="isolated", route="closed", verified=True,
                      drained=True, caughtUp=True, manifest=s["manifest"])
            self.advance("ready")
        if s["phase"] == "ready":
            self.guard(ready=True)
            if action == "stage":
                return
            self.advance("handoff")
        if s["phase"] == "handoff":
            self.guard(ready=True)
            if storage:
                result = self.storage("status")
                if result["phase"] == "sealed":
                    result = self.storage("handoff")
                require(result["phase"] == "handed-off" and result["seal"] == s["seal"]
                        and result["postgresManifest"] == s["manifest"], "Storage handoff mismatch")
            self.advance("switch")
        active = dict(source="fenced", target="active", route="target", verified=True, manifest=s.get("manifest"))
        if s["phase"] == "switch":
            # A lost response is ambiguous. Inspect before retrying the same guarded CAS.
            observed = self.site("inspect", source="fenced", verified=True, manifest=s["manifest"])
            if observed.get("route") == "closed":
                require(observed.get("target") == "isolated" and observed.get("drained") is True and
                        observed.get("caughtUp") is True, "unsafe switch conditions")
                self.site("switch", **active)
            else:
                require(observed.get("route") == "target" and observed.get("target") == "active", "unknown routing")
            self.advance("verify")
        if s["phase"] in ("verify", "active"):
            self.site("inspect", **active, healthy=True)
            self.advance("active")


def execute(opts, call=invoke, coordinator=Cutover):
    directory = opts.state
    st = directory.lstat()
    require(directory.is_absolute() and directory.resolve(strict=True) == directory and stat.S_ISDIR(st.st_mode)
            and st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700, "use a private 0700 state directory")
    fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        path = directory / "cutover.json"
        s = parse(read(path)) if path.exists() else {}
        if opts.action != "status":
            coordinator(opts, s, call).run()
        require(s, "attempt has not started")
        return {k: s[k] for k in ("attempt", "phase", "manifest", "seal") if k in s}
    finally:
        os.close(fd)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=("stage", "commit", "abort", "status"))
    p.add_argument("--state", type=Path, required=True)
    p.add_argument("--plan", type=Path)
    p.add_argument("--adapter", type=Path)
    p.add_argument("--confirm")
    opts = p.parse_args()
    if opts.action != "status" and not (opts.adapter and opts.plan and opts.confirm):
        p.error("supply --adapter, --plan and --confirm PROJECT_ID")
    os.umask(0o077)
    print(json.dumps(execute(opts), sort_keys=True))


if __name__ == "__main__":
    try:
        main()
    except Blocked as exc:
        sys.exit(str(exc))
    except Exception:
        sys.exit("Cutover interrupted. Inspect status and site isolation before resuming the same attempt.")

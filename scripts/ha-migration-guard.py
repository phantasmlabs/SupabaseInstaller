#!/usr/bin/python3 -I
"""Exclusive migration authority for dedicated systemd writer gateways and PostgreSQL 17."""
import contextlib
import fcntl
import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import sqlite3
import stat
import subprocess
import sys

spec = importlib.util.spec_from_file_location("site_adapter", Path(__file__).with_name("ha-site.py"))
site = importlib.util.module_from_spec(spec)
spec.loader.exec_module(site)
check = site.check
ETC = Path("/etc/supabase-ha-migration")
STATE = Path("/var/lib/supabase-ha-migration")
SYSTEM = "/usr/bin/systemctl"
HEX = "[0-9a-f]{64}"


def read(path):
    return json.loads(site.safe(path), object_pairs_hook=site.unique)


def private(directory):
    check(directory.is_absolute() and directory.resolve(strict=True) == directory
          and directory.stat().st_uid == os.geteuid() and stat.S_IMODE(directory.stat().st_mode) == 0o700)


def database(cfg, side):
    # Connections use fixed, independently enrolled TLS services and a read-only transaction.
    path = Path(cfg["pgServices"])
    check(site.digest(site.safe(path)) == cfg["pgServicesSHA256"] and not path.stat().st_mode & 0o077)
    manifest = ("encode(pg_catalog.sha256(pg_catalog.pg_read_binary_file('backup_manifest')), 'hex')"
                if side == "target" else "NULL")
    sql = f"""SELECT json_build_object('systemId',system_identifier::text,
      'primary', NOT pg_is_in_recovery(), 'version', current_setting('server_version_num')::int / 10000,
      'clients',(SELECT count(*) FROM pg_stat_activity WHERE backend_type='client backend'
                 AND pid<>pg_backend_pid()), 'prepared',(SELECT count(*) FROM pg_prepared_xacts),
      'replicas',(SELECT count(DISTINCT client_addr) FROM pg_stat_replication
                  WHERE state='streaming' AND replay_lsn>=pg_current_wal_flush_lsn()),
      'manifest',{manifest}) FROM pg_control_system()"""
    env = dict(PATH="/usr/bin:/bin", LC_ALL="C", PGSERVICEFILE=str(path), PGCONNECT_TIMEOUT="5",
               PGOPTIONS="-c default_transaction_read_only=on -c search_path=pg_catalog -c statement_timeout=8000")
    output = subprocess.run(["/usr/lib/postgresql/17/bin/psql", "-XAtqw", "-v", "ON_ERROR_STOP=1",
                             "-d", f"service={side} sslmode=verify-full", "-c", sql],
                            check=True, capture_output=True, timeout=15, env=env)
    return json.loads(output.stdout, object_pairs_hook=site.unique)


class Guard:
    def __init__(self, cfg, r, directory):
        self.cfg, self.r = cfg, r
        check(r["direction"] in ("to-cluster", "to-standalone"))
        check(re.fullmatch("[a-zA-Z0-9_-]{1,128}", r["projectId"]) and re.fullmatch(HEX, r["plan"]))
        check(all(re.fullmatch("[a-f0-9]{32}", r[k]) for k in ("attempt", "challenge")))
        plan = read(cfg["planFile"])
        check(site.digest(site.encode(plan)) == r["plan"])
        check(all(plan[k] == r[k] for k in ("origin", "systemId", "direction", "projectId",
                                              "signingSHA256", "pgsodiumSHA256")))
        check(site.digest(site.safe(plan["serviceFile"])) == cfg["replicationSHA256"])
        storage = site.digest(site.encode(read(plan["storage"]))) if plan["storage"] else None
        check(storage == cfg["storageSHA256"])
        self.writers = cfg["gateways"]
        names = [cfg["deployUnit"], cfg["replicationUnit"]]
        for side in ("source", "target"):
            check(isinstance(self.writers[side], list) and self.writers[side])
            names.extend(self.writers[side])
        check(len(names) == len(set(names)) and
              all(re.fullmatch(r"supabase-[A-Za-z0-9_@.-]+\.service", n) for n in names))
        self.path = directory / (r["projectId"] + ".json")
        self.s = read(self.path) if self.path.exists() else {}
        binding = site.digest(site.encode(cfg))
        if self.s.get("attempt") != r["attempt"]:
            check(r["operation"] == "acquire" and cfg["previousAttempt"] == self.s.get("attempt"))
            check(not self.s or self.s["phase"] in ("aborted", "active"))
            retired = self.s.get("retired", []) + ([self.s["attempt"]] if self.s else [])
            check(r["attempt"] not in retired and r["fence"] is None)
            self.s = dict(attempt=r["attempt"], plan=r["plan"], binding=binding, phase="source",
                          retired=retired, challenges=[], fence=secrets.token_hex(16))
        s = self.s
        check(s["binding"] == binding and s["plan"] == r["plan"] and r["challenge"] not in s["challenges"])
        check(r["fence"] is None or r["fence"] == s["fence"])
        s["challenges"].append(r["challenge"])
        self.save(s["phase"])

    def save(self, phase, **kwargs):
        self.s.update(phase=phase, **kwargs)
        site.atomic(self.path, site.encode(self.s))

    def gates(self, side, enabled, change=False):
        site.Site.units(self, side, enabled, change)

    def source(self):
        self.gates("source", False)
        site.command([SYSTEM, "is-active", "--quiet", self.cfg["replicationUnit"]])
        db = database(self.cfg, "source")
        check(db["primary"] is True and db["systemId"] == self.r["systemId"] and db["version"] == 17
              and db["clients"] == db["prepared"] == 0)

    def storage_handoff(self):
        if self.cfg["storageSHA256"] is None:
            return
        directory = Path(self.cfg["cutover"]) / "storage"
        private(directory)
        path = directory / "storage.sqlite"
        st = path.lstat()
        check(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_uid == os.geteuid()
              and stat.S_IMODE(st.st_mode) == 0o600)
        with contextlib.closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
            meta = json.loads(db.execute("SELECT meta FROM migration WHERE id=1").fetchone()[0],
                              object_pairs_hook=site.unique)
        check(meta["phase"] == "handed-off" and "intent" not in meta
              and meta["plan"] == self.cfg["storageSHA256"] and meta["seal"] == self.s["seal"]
              and meta["postgresManifest"] == self.s["manifest"]
              and all(meta[k] == self.r[k] for k in ("projectId", "systemId", "direction")))

    def target(self):
        cfg, r = self.cfg, self.r
        check(self.s["clone"] == r["clone"] and self.s["manifest"] == r["manifest"] and self.s["seal"] == r["seal"])
        site.command([SYSTEM, "is-active", "--quiet", cfg["deployUnit"]])
        db = database(cfg, "target")
        check(db["primary"] is True and db["systemId"] == r["systemId"] and db["version"] == 17
              and db["manifest"] == r["manifest"] and db["replicas"] == (2 if r["direction"] == "to-cluster" else 0))
        for field in ("signing", "pgsodium"):
            check(site.digest(site.safe(cfg[field + "File"])) == r[field + "SHA256"])
        check(re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?", cfg["targetOrigin"])
              and cfg["targetOrigin"] != r["origin"] and re.fullmatch("/[A-Za-z0-9._/-]+", cfg["healthPath"]))
        site.probe(cfg["targetOrigin"], cfg["healthPath"])

    def start(self):
        r, cfg = self.r, self.cfg
        self.source()
        self.gates("target", False)
        clone = Path(r["clone"])
        check(clone.parent == Path(cfg["cutover"]) and re.fullmatch("clone-[a-f0-9]{24}", clone.name))
        pg = read(clone / "migration.json")
        check(pg["phase"] == "isolated" and pg["pgMajor"] == 17 and re.fullmatch(HEX, r["manifest"])
              and all(pg[k] == r[k] for k in ("projectId", "systemId", "direction"))
              and pg["manifestSHA256"] == r["manifest"] and pg.get("storageSeal") == r["seal"]
              and pg["sourceServiceSHA256"] == cfg["replicationSHA256"]
              and pg.get("storagePlan") == cfg["storageSHA256"])
        check(r["seal"] is None if cfg["storageSHA256"] is None else re.fullmatch(HEX, r["seal"]))
        if self.s["phase"] == "fenced":
            self.save("starting", clone=str(clone), manifest=r["manifest"], seal=r["seal"])
        check(all(r[k] == self.s[k] for k in ("clone", "manifest", "seal")))
        if self.s["phase"] == "starting":
            site.command([SYSTEM, "start", "--no-block", cfg["deployUnit"]])
        self.target()
        self.save("ready")

    def run(self):
        r, s = self.r, self.s
        op, phase = r["operation"], s["phase"]
        if op in ("acquire", "isolate"):
            check(phase == "source")
        elif op == "drain":
            check(phase in ("source", "draining", "fenced"))
            if phase != "fenced":
                self.gates("target", False)
                self.save("draining")
                self.gates("source", False, True)
                self.source()
                self.save("fenced")
        elif op in ("start", "activate"):
            check(r["fence"] == s["fence"])
            if op == "start":
                check(phase in ("fenced", "starting", "ready"))
                self.start()
            else:
                check(phase in ("ready", "activating", "active"))
                self.storage_handoff()
                if phase != "active":
                    self.source()
                    self.target()
                    if phase == "ready":
                        self.gates("target", False)
                    self.save("activating")
                    self.gates("target", True, True)
                    self.save("active")
        elif op == "abort":
            check(phase in ("source", "draining", "fenced", "starting", "ready", "aborting", "aborted"))
            if phase != "aborted":
                self.save("aborting")
                self.gates("target", False, True)
                self.gates("target", False)
                if "clone" in s:
                    site.command([SYSTEM, "stop", self.cfg["deployUnit"]])
                self.gates("source", True, True)
                self.save("aborted")
        else:
            check((op == "inspect" and phase in ("source", "fenced", "starting", "ready"))
                  or (op == "discarded" and phase == "aborted") or (op == "active" and phase == "active"))
        fenced = s["phase"] not in ("source", "aborted")
        active = s["phase"] == "active"
        ready = s["phase"] in ("ready", "active")
        self.gates("target", active)
        if fenced:
            self.source()
        else:
            self.gates("source", True)
        if ready:
            self.target()
        result = {k: r[k] for k in ("projectId", "systemId", "attempt", "plan", "operation", "challenge")}
        if ready:
            result.update({k: r[k] for k in ("manifest", "seal", "pgsodiumSHA256", "signingSHA256")})
        return dict(result, source="fenced" if fenced else "active", target="active" if active else "isolated",
                    fence=s["fence"] if fenced else None, drained=fenced, exclusive=True, verified=ready,
                    caughtUp=ready, discarded=s["phase"] == "aborted")


def main():
    check(os.geteuid() == 0 and len(sys.argv) == 1)
    os.umask(0o077)
    private(ETC)
    private(STATE)
    request = json.loads(sys.stdin.buffer.read(65537), object_pairs_hook=site.unique)
    check(re.fullmatch(HEX, request["plan"]))
    cfg = read(ETC / (request["plan"] + ".json"))
    fd = os.open(STATE, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        result = Guard(cfg, request, STATE).run()
        sys.stdout.buffer.write(site.encode(result))
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        sys.exit("Migration authority denied the request. Check the enrolled services and database evidence.")

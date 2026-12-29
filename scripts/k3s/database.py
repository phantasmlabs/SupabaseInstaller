"""Opt-in, single Docker authority PostgreSQL pool. Never attach Patroni members."""
import argparse
import json
import secrets
import fcntl
import os
from pathlib import Path
import re
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import db_promote
import db_replica
import db_route


def check(ok, why):
    if not ok:
        raise ValueError(why)


def docker(*args, body=None):
    try:
        result = subprocess.run(["docker", *args], input=body.encode() if isinstance(body, str) else body,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=3600 if "bash" in args else 75,
                                check=True)
    except (OSError, subprocess.SubprocessError):
        raise ValueError("Docker operation failed: " + args[0] + "; inspect local container logs") from None
    return result.stdout.decode().strip()


def validate(cfg):
    check(isinstance(cfg, dict) and set(cfg) - {"minStandbys"} == {"pool", "nodes", "proxy", "directory", "readConnections",
                                              "maxLagBytes", "failureWindows"}, "invalid database policy")
    check(re.fullmatch("[a-z][a-z0-9-]{1,48}", cfg["pool"]), "invalid pool")
    check(type(cfg.get("minStandbys", 1)) is int and cfg.get("minStandbys", 1) in (1, 2),
          "expected one or two minimum standbys")
    names = cfg["nodes"] + [cfg["proxy"]]
    check(len(names) == len(set(names)) == 4 and all(re.fullmatch(cfg["pool"] + "-[a-z0-9]{1,12}", n)
          for n in names), "expected three dedicated nodes and one proxy")
    check(all(type(cfg[k]) is int and cfg[k] > 0 for k in ("readConnections", "maxLagBytes", "failureWindows"))
          and cfg["failureWindows"] >= 2, "invalid thresholds")
    check(Path(cfg["directory"]).is_absolute(), "expected absolute proxy directory")


def claim(directory, operation):
    # Different state directories must not drive competing failover intents.
    owner = Path(directory) / ".sbi-db-owner"
    fd = os.open(owner, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "r+") as stream:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        check(os.fstat(fd).st_nlink == 1, "unsafe database owner marker")
        current = stream.read()
        if current:
            check(current == operation, "another ledger owns this pool")
        else:
            stream.write(operation)
            stream.flush()
            os.fsync(fd)


def inspect(cfg):
    names = cfg["nodes"] + [cfg["proxy"]]
    rows = json.loads(docker("inspect", "--type=container", *names))
    ids = {}
    for name, row in zip(names, rows):
        meta = row["Config"]
        check(row["Name"] == "/" + name and meta["Labels"]["sbi.database"] == cfg["pool"],
              "foreign database container")
        if name != cfg["proxy"]:
            check(row["Path"] == "sleep" and row["Args"] == ["infinity"] and
                  row["HostConfig"]["RestartPolicy"]["Name"] == "no" and
                  "PGDATA=" + db_promote.PGDATA in meta["Env"], "unsafe database supervisor")
        ids[name] = row["Id"]
    check(len(ids) == 4, "incomplete inventory")
    return ids


class Pool:
    def __init__(self, cfg, journal):
        validate(cfg)
        self.cfg, self.journal = cfg, journal
        self.ids = inspect(cfg)
        self.d = journal.read()
        if self.d is None:
            primary = cfg["nodes"][0]
            system = self.identity(primary, False)
            self.d = dict(operation=secrets.token_hex(16), plan=cfg, identity=self.ids, system=system, primary=primary, replicas=[],
                          phase="steady", sample=None, failures=0, events=[])
            self.save("registered", primary)
        check(self.d["identity"] == self.ids and self.d["plan"] == cfg, "container or policy changed")
        claim(cfg["directory"], self.d["operation"])

    def save(self, action=None, node=None):
        if action:
            self.d["events"] = (self.d["events"] + [dict(at=time.time(), action=action, node=node)])[-100:]
        self.journal.write(self.d)

    def run(self, node, *args, body=None):
        return docker("exec", "-i", "-u", "postgres", "-e", "PGCONNECT_TIMEOUT=3",
                      self.ids[node], *args, body=body)

    def sql(self, node, sql):
        return self.run(node, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-d", "postgres", "-c", sql)

    def identity(self, node, standby):
        system = self.sql(node, "SELECT (pg_control_system()).system_identifier WHERE pg_is_in_recovery() = "
                          + ("true" if standby else "false"))
        check(system.isdigit(), "unexpected database role")
        return system

    def stopped(self, node):
        return docker("inspect", "-f", "{{.State.Status}}", self.ids[node]) == "exited"

    def fence(self, node):
        if not self.stopped(node):
            docker("kill", self.ids[node])
        return self.stopped(node)

    def disable(self):
        db_route.disable(self.cfg["directory"], self.cfg["proxy"])

    def sync(self, primary, standby):
        setting = 'FIRST 1 ("' + standby + '")'
        if self.sql(primary, "SHOW synchronous_standby_names") != setting:
            self.d["sample"] = None
            self.save()
            self.sql(primary, "ALTER SYSTEM SET synchronous_standby_names = '" + setting + "'")
            self.sql(primary, "SELECT pg_reload_conf()")
        self.d["sample"] = db_promote.sample(self.run, primary, standby)
        self.save()

    def recover(self):
        d = self.d
        if d["phase"] == "promoting":
            self.disable()
            old = d["primary"]
            new = db_promote.promote(self.run, self.fence, d["sample"])
            d.update(primary=new, replicas=[], sample=None, failures=0, phase="rebuild",
                     rebuild=[n for n in d["replicas"] if n != new] + [old])
            self.save("promoted", new)
        if len(d["replicas"]) == 1:
            self.protect()
        while d["rebuild"]:
            n = d["rebuild"][0]
            if d["phase"] == "rebuild":
                check(self.fence(n), "cannot isolate former member")
                d["phase"] = "seeding"
                self.save("fenced", n)
            if self.stopped(n):
                docker("start", self.ids[n])
            self.seed(n, True)
            d["rebuild"].pop(0)
            d["phase"] = "rebuild"
            self.save("rejoined", n)
            if len(d["replicas"]) == 1:
                self.protect()

        d["phase"] = "steady"
        self.save()

    def protect(self):
        d = self.d
        self.sync(d["primary"], d["replicas"][0])
        db_route.reconcile(self.run, d["primary"], d["replicas"], self.cfg["directory"], self.cfg["proxy"],
                           max_lag_bytes=self.cfg["maxLagBytes"], system_id=d["system"])

    def seed(self, n, rejoin=False):
        d = self.d
        check(self.identity(d["primary"], False) == d["system"], "source identity changed")
        system = db_replica.seed(self.run, n, d["primary"], rejoin=rejoin)
        check(system == d["system"], "unexpected backup identity")
        d["replicas"].append(n)

    def tick(self):
        d, cfg = self.d, self.cfg
        if d["phase"] != "steady":
            self.recover()
        p = d["primary"]
        try:
            system = self.identity(p, False)
        except ValueError:
            self.disable()
            d["failures"] += 1
            self.save()
            if d["failures"] < cfg["failureWindows"]:
                return dict(action="suspect", failures=d["failures"])
            # A SQL error alone (e.g. connection exhaustion) is not proof of failure.
            if not self.stopped(p):
                self.run(p, "sh", "-ec", 'rc=0; pg_ctl -D "$PGDATA" status || rc=$?; test "$rc" = 3')
            check(d["sample"] and len(d["replicas"]) == 2, "no verified three-node failover")
            other = d["replicas"][1]
            check(self.identity(other, True) == d["system"], "third member unavailable")
            check(d["sample"]["candidate"] == d["replicas"][0] and d["sample"]["primary"] == p
                  and d["sample"]["system"] == d["system"], "outdated promotion intent")
            d["phase"] = "promoting"
            self.save("promoting", d["replicas"][0])
            self.recover()
            p = d["primary"]
            system = self.identity(p, False)
        if system != d["system"]:
            self.disable()
            raise ValueError("primary identity changed")
        d["failures"] = 0
        self.save()
        if not d["replicas"]:
            self.seed(cfg["nodes"][1])
            self.save("seeded", d["replicas"][0])
        sync = d["replicas"][0]
        if not d["sample"]:
            self.sync(p, sync)
        route = db_route.reconcile(self.run, p, d["replicas"], cfg["directory"], cfg["proxy"],
                                   max_lag_bytes=cfg["maxLagBytes"], system_id=system)
        self.sync(p, sync)
        if len(d["replicas"]) == 1:
            # Count connections on the read endpoint's standby only.
            demand = int(self.sql(sync, "SELECT count(*) FROM pg_stat_activity WHERE backend_type='client backend' "
                                        "AND usename <> 'postgres'"))
            if cfg.get("minStandbys", 1) == 2 or demand >= cfg["readConnections"]:
                n = next(n for n in cfg["nodes"] if n not in [p, sync])
                self.seed(n)
                self.save("expanded", n)
                return dict(action="expanded", node=n, demand=demand)
        return dict(action="routed", **route)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=["init-proxy", "status", "tick", "run"])
    parser.add_argument("--state", type=Path)
    parser.add_argument("--policy", type=Path)
    parser.add_argument("--interval", type=int, default=10)
    args = parser.parse_args()
    os.umask(0o077)
    try:
        if args.action == "init-proxy":
            check(args.policy, "policy required")
            cfg = json.loads(args.policy.read_text())
            validate(cfg)
            db_route.initialize(cfg["directory"])
            return
        check(args.state, "state directory required")
        if args.action == "status":
            print(json.dumps(checkpoint.snapshot(args.state)))
            return
        check(args.policy and 2 <= args.interval <= 60, "policy and interval 2..60 required")
        cfg = json.loads(args.policy.read_text())
        with checkpoint.locked(args.state) as journal:
            while True:
                try:
                    result = Pool(cfg, journal).tick()
                except ValueError as error:
                    if args.action == "tick":
                        raise
                    result = dict(action="blocked", reason=str(error))
                print(json.dumps(result), flush=True)
                if args.action == "tick":
                    break
                time.sleep(args.interval)
    except (ValueError, OSError, KeyError, TypeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()

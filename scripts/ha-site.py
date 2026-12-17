#!/usr/bin/python3 -I
"""Single authority, dedicated Nginx origin and systemd writer groups for ha-cutover."""
import fcntl
import hashlib
import http.client
import ipaddress
import json
import os
import pwd
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import tempfile
from urllib.parse import urlsplit


def check(ok):
    if not ok:
        raise ValueError("inconsistent site evidence")


def unique(pairs):
    result = dict(pairs)
    check(len(result) == len(pairs))
    return result


def encode(obj):
    return json.dumps(obj, separators=(",", ":"), sort_keys=True, allow_nan=False).encode()


def digest(data):
    return hashlib.sha256(data).hexdigest()


def safe(path):
    p = Path(path)
    check(p.is_absolute() and p.resolve(strict=True) == p)
    for parent in p.parents:
        st = parent.stat()
        check(st.st_uid in (0, os.geteuid()) and (not st.st_mode & 0o022 or
              (st.st_uid == 0 and st.st_mode & stat.S_ISVTX)))
    st = p.stat()
    check(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_uid in (0, os.geteuid())
          and not st.st_mode & 0o022)
    return p.read_bytes()


def atomic(path, data):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, path)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def command(args, payload=None):
    env = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"}
    if args[:3] == ["/usr/bin/python3", "-I", "-B"]:
        check(os.geteuid() == 0)
        env["HOME"] = pwd.getpwuid(0).pw_dir
    result = subprocess.run(args, input=encode(payload) if payload else b"", stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, check=True, timeout=240,
                            env=env)
    return result.stdout


def snippet(cfg, route):
    # Only private, fixed upstream addresses can appear in a generated directive.
    if route == "closed":
        body = "return 503;"
    else:
        address, port = cfg[route].split(":")
        ip = ipaddress.IPv4Address(address)
        check(ip.is_private and not ip.is_unspecified and not ip.is_multicast
              and re.fullmatch(r"[1-9][0-9]{0,4}", port) and int(port) <= 65535)
        body = f"""proxy_pass http://{ip}:{port};
    proxy_http_version 1.1;
    proxy_set_header Host $http_host;
    proxy_set_header X-Forwarded-Proto https;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $sbi_connection;
    proxy_read_timeout 3600s;"""
    marker = digest(encode([cfg["plan"], route, body]))
    return f'''location = /_sbi_route {{
    add_header Cache-Control "no-store" always;
    return 200 "{marker}";
}}
location / {{
    {body}
}}
'''.encode(), marker


def probe(origin, path):
    url = urlsplit(origin)
    conn = http.client.HTTPSConnection(url.hostname, url.port or 443, timeout=8)
    try:
        conn.request("GET", path + "?check=" + secrets.token_hex(16), headers={"Cache-Control": "no-cache"})
        response = conn.getresponse()
        check(response.status == 200)
        return response.read(1024)
    finally:
        conn.close()


def guard_command(cfg):
    peer = cfg.get("guardPeer")
    if peer is None:
        check(digest(safe(cfg["guard"])) == cfg["guardSHA256"])
        return [cfg["guard"]]
    check("guard" not in cfg and "guardSHA256" not in cfg)
    check(re.fullmatch(r"[a-z_][a-z0-9_-]{0,30}@[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}", peer))
    hosts, key = cfg["guardKnownHosts"], cfg["guardKey"]
    check(re.fullmatch(r"/[A-Za-z0-9_./-]+", hosts) and digest(safe(hosts)) == cfg["guardKnownHostsSHA256"])
    check(safe(key) and not Path(key).stat().st_mode & 0o077)
    return ["/usr/bin/ssh", "-F", "/dev/null", "-T", "-i", key, "-o", "BatchMode=yes",
            "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10",
            "-o", "GlobalKnownHostsFile=/dev/null", "-o", "UserKnownHostsFile=" + hosts,
            "-o", "ClearAllForwardings=yes", peer, "/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/ha-guard.py"]


class Electing(Exception):
    """The live controller has fenced A but has not yet confirmed a successor."""


def writer(record):
    primary = record.get("primary", "A")
    epoch = record.get("writerEpoch", "0")
    replicas = record.get("standbys", ["B", "C"])
    fenced = record.get("fenced", [])
    check((primary == "A" and replicas == ["B", "C"] and not fenced and epoch == "0")
          or (primary in ("B", "C") and replicas == [s for s in "BC" if s != primary]
              and fenced == ["A"] and re.fullmatch("[1-9][0-9]{0,19}", epoch)))
    return dict(primary=primary, writerEpoch=epoch, standbys=replicas, fenced=fenced)


class Site:
    def __init__(self, cfg, request, directory):
        self.topology = None
        self.cfg, self.r, self.path = cfg, request, directory / "authority.json"
        self.region = request["direction"] == "region"
        self.include = Path(cfg["include"])
        self.writers = cfg["writers"]
        check(self.writers["target"] and (self.region or self.writers["source"]))
        check(re.fullmatch("/[A-Za-z0-9._/-]+", cfg["healthPath"]) and cfg["healthPath"] != "/_sbi_route")
        names = self.writers["target"] + self.writers["source"]
        check(len(set(names)) == len(names) and all(re.fullmatch(r"supabase-[a-zA-Z0-9_@.-]+\.service", n)
                                                     for n in names))
        check(request["plan"] == cfg["plan"] and re.fullmatch("[0-9a-f]{64}", cfg["plan"]))
        check(re.fullmatch("[0-9a-f]{32}", request["attempt"]) and re.fullmatch("[0-9a-f]{32}", request["nonce"]))
        plan = json.loads(safe(cfg["planFile"]), object_pairs_hook=unique)
        check(digest(encode(plan)) == cfg["plan"])
        fields = ["projectId", "direction", "origin", "systemId", "signingSHA256", "pgsodiumSHA256"]
        if self.region:
            fields += ["destination", "manifestSHA256"]
            check(plan["recovery"] == request["clone"])
        check(all(plan[k] == (request["manifest"] if k == "manifestSHA256" else request[k]) for k in fields))
        if request["clone"] and request["manifest"]:
            path = Path(request["clone"]) / ("isolated.json" if self.region else "migration.json")
            record = json.loads(safe(path), object_pairs_hook=unique)
            check(record["phase"] == "isolated" and record["manifestSHA256"] == request["manifest"]
                  and all(record[k] == request[k] for k in ("projectId", "systemId")))
            if self.region:
                check(all(record[k] == request[k] for k in ("destination", "catalog", "objects")))
            else:
                check(record["direction"] == request["direction"] and record.get("storageSeal") == request["seal"])
        check(plan["origin"].startswith("https://") and cfg["source"] != cfg["target"])
        for field, path in (("signingSHA256", "signingFile"), ("pgsodiumSHA256", "pgsodiumFile")):
            check(digest(safe(cfg[path])) == plan[field])
        self.guard_args = guard_command(cfg)
        if self.region:
            for field in ("control", "controlConfig", "rebuild", "rebuildConfig"):
                check(digest(safe(cfg[field])) == cfg[field + "SHA256"])
            self.enrollment = json.loads(safe(cfg["controlConfig"]), object_pairs_hook=unique)
            check(self.enrollment["targetUnits"] == self.writers["target"]
                  and self.enrollment["rebuildConfig"] == cfg["rebuildConfig"]
                  and self.enrollment["rebuildSHA256"] == cfg["rebuildConfigSHA256"]
                  and Path(cfg["control"]).with_name("ha-rebuild.py") == Path(cfg["rebuild"]))
        self.state = json.loads(safe(self.path), object_pairs_hook=unique) if self.path.exists() else {}
        if self.state:
            check(self.state["config"] == digest(encode(cfg)) and self.state["attempt"] == request["attempt"])
            check(request["fence"] is None or request["fence"] == self.state.get("fence"))
            if self.state.get("clone"):
                check(all(self.state[k] == request[k] for k in ("clone", "seal", "manifest")))
        else:
            check(request["action"] in (("fence", "abort") if self.region else ("isolate", "abort"))
                  and request["fence"] is None)
            self.state.update(attempt=request["attempt"], config=digest(encode(cfg)))

    def save(self, phase, **values):
        self.state.update(phase=phase, **values)
        atomic(self.path, encode(self.state))

    def live(self, name):
        data, marker = snippet(self.cfg, name)
        check(safe(self.include) == data)
        check(probe(self.r["origin"], "/_sbi_route") == marker.encode())

    def route(self, before, after):
        old, new = [snippet(self.cfg, r)[0] for r in (before, after)]
        value = safe(self.include)
        check(value in (old, new))
        if value == old:
            self.live(before)
            atomic(self.include, new)
        command(["/usr/sbin/nginx", "-t"])
        # A graceful reload alone leaves old WebSockets and keep-alives alive.
        command(["/usr/bin/systemctl", "restart", "nginx.service"])
        self.live(after)

    def units(self, side, enabled, change=False):
        system = "/usr/bin/systemctl"
        for unit in self.writers[side]:
            if change:
                if enabled:
                    command([system, "unmask", unit])
                    command([system, "enable", "--now", unit])
                else:
                    command([system, "mask", "--now", unit])
            output = command([system, "show", "-p", "ActiveState", "-p", "UnitFileState", unit])
            info = dict(line.split("=", 1) for line in output.decode().splitlines())
            check(info == ({"ActiveState": "active", "UnitFileState": "enabled"} if enabled else
                           {"ActiveState": "inactive", "UnitFileState": "masked"}))

    def guard(self, operation, fenced, ready=False):
        # The independent authority accounts for direct clients, object credentials,
        # remote jobs and the database boundary that a reverse proxy cannot see.
        req = dict(self.r, fence=self.state.get("fence", self.r["fence"]), operation=operation, challenge=secrets.token_hex(16))
        if self.region:
            req["upstream"] = self.cfg["target"]
            if self.topology:
                req.update(self.topology)
            if "control" in self.state:
                req["term"] = self.state["control"]["term"]
        result = json.loads(command(self.guard_args, req), object_pairs_hook=unique)
        expected = {k: req[k] for k in ("projectId", "systemId", "attempt", "plan", "operation", "challenge")}
        expected.update(exclusive=True, source="fenced" if fenced else "active",
                        target="active" if operation in ("activate", "active") else "isolated")
        if fenced:
            expected.update(drained=True)
            check(re.fullmatch("[a-zA-Z0-9_-]{1,128}", result["fence"]))
            if self.state.get("fence"):
                expected["fence"] = self.state["fence"]
        if ready:
            expected.update(verified=True, caughtUp=True, manifest=req["manifest"], seal=req["seal"],
                            signingSHA256=req["signingSHA256"], pgsodiumSHA256=req["pgsodiumSHA256"])
        if self.region:
            if self.topology:
                expected.update(self.topology)
            expected.update(externalFence=True, oldRegionDenied=True, credentialsVerified=True, upstream=req["upstream"],
                            **{k: req[k] for k in ("destination", "catalog", "objects", "manifest")})
        if operation in ("abort", "discarded"):
            expected.update(discarded=True)
        check(all(type(result[k]) is type(v) and result[k] == v for k, v in expected.items()))
        return result.get("fence")

    def rebuild(self, action):
        if not self.region:
            return
        cfg, r = self.cfg, self.r
        check(digest(safe(cfg["rebuild"])) == cfg["rebuildSHA256"]
              and digest(safe(cfg["rebuildConfig"])) == cfg["rebuildConfigSHA256"])
        args = ["/usr/bin/python3", "-I", "-B", cfg["rebuild"], action,
                "--config", cfg["rebuildConfig"], "--recovery", r["clone"],
                "--manifest-sha256", r["manifest"], "--fence", self.state["fence"], "--attempt", r["attempt"]]
        reply = json.loads(command(args), object_pairs_hook=unique)
        check(reply["phase"] == ("stopped" if action == "stop" else "running"))
        check(reply["manifestSHA256"] == r["manifest"] and reply["fence"] == self.state["fence"]
              and all(reply[k] == r[k] for k in ("attempt", "systemId", "projectId")))
        if action != "stop":
            actual = writer(reply)
            check(actual["primary"] == "A" or (self.state["phase"] in ("target", "electing", "quarantined")
                  and self.topology == actual))
            check(self.topology is None or self.topology == actual)
            self.topology = actual
            check(reply["caughtUp"] is True and all(reply[k] == r[k] for k in ("destination", "catalog", "objects", "pgsodiumSHA256")))

    def control(self, action):
        if not self.region:
            return
        cfg, r = self.cfg, self.r
        args = ["/usr/bin/python3", "-I", "-B", cfg["control"], action,
                "--config", cfg["controlConfig"], "--recovery", r["clone"],
                "--manifest-sha256", r["manifest"], "--fence", self.state["fence"], "--attempt", r["attempt"]]
        result = json.loads(command(args), object_pairs_hook=unique)
        pending = (action == "inspect" and self.state["phase"] in ("target", "electing")
                   and result["phase"] == "electing" and result["primary"] is None and result["fenced"] == ["A"])
        check((pending or result["phase"] == ("stopped" if action == "stop" else "armed"))
              and result["manifestSHA256"] == r["manifest"] and result["fence"] == self.state["fence"]
              and all(result[k] == r[k] for k in ("projectId", "systemId", "attempt")))
        check(all(result[k] == self.enrollment[k] for k in ("controller", "witness", "clusterId", "rebuildSHA256")))
        if action == "stop":
            return
        binding = {k: result[k] for k in ("controller", "witness", "term")}
        check(all(isinstance(x, str) and x for x in binding.values())
              and re.fullmatch("[1-9][0-9]{0,19}", binding["term"])
              and binding["controller"] != binding["witness"])
        if action == "arm" and "control" not in self.state:
            self.save("starting", control=binding)
        check(self.state["control"] == binding)
        if pending:
            raise Electing()
        actual = writer(result)
        check(self.topology is None or self.topology == actual)
        self.topology = actual

    def run(self):
        r, s = self.r, self.state
        action, phase = r["action"], s.get("phase")
        if phase is None:
            # Authority must grant this attempt exclusive control before any local mutation.
            if self.region:
                self.live("closed")
            epoch = self.guard("acquire", self.region)
            if self.region:
                s["fence"] = epoch
        if action == "isolate":
            check(not self.region and phase in (None, "isolating", "source"))
            self.live("source")
            self.save("isolating")
            self.units("target", False, True)
            self.guard("isolate", False)
            self.save("source")
        elif action in ("drain", "fence"):
            check(self.region == (action == "fence"))
            check(phase in ((None, "closing", "closed") if self.region else ("source", "closing", "closed")))
            if phase != "closed":
                self.units("target", False, True)
                self.save("closing")
                if self.region:
                    self.live("closed")
                else:
                    self.route("source", "closed")
                    self.units("source", False, True)
                epoch = self.guard(action, True)
                self.save("closed", fence=epoch)
        elif action == "start":
            check(phase in ("closed", "starting", "ready") and r["fence"] == s["fence"]
                  and re.fullmatch("[0-9a-f]{64}", r["manifest"]))
            self.live("closed")
            self.guard("inspect", True)
            self.save("starting", **{k: r[k] for k in ("manifest", "clone", "seal")})
            self.rebuild("start")
            self.control("arm")
            self.guard("start", True, True)
            self.save("ready")
        elif action == "switch":
            check(phase in ("ready", "switching", "target") and r["fence"] == s["fence"])
            if phase == "ready":
                self.observe()
                self.save("switching", intent=r, monitor=dict(r, action="inspect") if self.region else None)
            if phase != "target":
                self.rebuild("inspect")
                self.control("inspect")
                self.guard("activate", True, True)
                self.control("inspect")
                self.units("target", True, True)
                self.route("closed", "target")
                self.save("target", intent=None)
        elif action == "abort":
            check(phase not in ("switching", "target", "quarantined", "electing"))
            if phase != "aborted":
                self.save("aborting")
                self.units("target", False, True)
                if self.region and s.get("clone"):
                    self.control("stop")
                    self.rebuild("stop")
                if self.region:
                    self.live("closed")
                self.guard("abort", self.region)
                if not self.region:
                    self.units("source", True, True)
                    self.route("closed", "source")
                self.save("aborted")
        else:
            check(action == "inspect")
        return self.observe()

    def restore_traffic(self):
        # Only an operator may reopen a quarantined site under the same live term.
        check(self.region and self.state["phase"] in ("electing", "quarantined") and self.r["action"] == "inspect")
        self.live("closed")
        self.units("target", False)
        self.control("inspect")
        if self.state["phase"] == "electing":
            check(self.topology["primary"] in ("B", "C"))
        self.rebuild("inspect")
        self.guard("active", True, True)
        self.control("inspect")
        try:
            self.units("target", True, True)
            self.control("inspect")
            self.route("closed", "target")
            self.save("target")
            return self.observe()
        except Exception:
            self.save("quarantined")
            monitor(self.cfg, self.path.parent)
            raise

    def observe(self):
        phase = self.state["phase"]
        check(phase in ("closed", "starting", "ready", "source", "target", "aborted"))
        active = phase == "target"
        ready = active or phase == "ready"
        fenced = self.region or phase not in ("source", "aborted")
        route = "target" if active else "closed" if fenced else "source"
        self.live(route)
        self.units("target", active)
        if not self.region:
            self.units("source", not fenced)
        if ready:
            self.control("inspect")
            self.rebuild("inspect")
        operation = "active" if active else "discarded" if phase == "aborted" else "inspect"
        epoch = self.guard(operation, fenced, ready)
        result = dict(self.r, source="fenced" if fenced else "active", target="active" if active else "isolated",
                      route=route, drained=fenced, verified=ready, caughtUp=ready, discarded=phase == "aborted",
                      fence=self.state.get("fence", epoch))
        if self.region:
            result.update(externalFence=True, oldRegionDenied=True, credentialsVerified=True)
        if active:
            probe(self.r["origin"], self.cfg["healthPath"])
            result["healthy"] = True
            if self.topology:
                result.update(self.topology)
        return result


def monitor(cfg, directory):
    """Resume only a witnessed election. Quarantine always needs operator intervention."""
    path = directory / "authority.json"
    if not path.exists():
        return
    state = json.loads(safe(path), object_pairs_hook=unique)
    if state["phase"] not in ("switching", "target", "quarantined", "electing") or not state.get("monitor"):
        return
    check(state["config"] == digest(encode(cfg)))
    request = dict(state["monitor"], nonce=secrets.token_hex(16))
    check(request["direction"] == "region" and request["action"] == "inspect")
    if state["phase"] in ("target", "electing"):
        try:
            site = Site(cfg, request, directory)
            if state["phase"] == "electing":
                return site.restore_traffic()
            return site.run()
        except Electing:
            if state["phase"] == "target":
                site.save("electing")
                try:
                    site.units("target", False, True)
                finally:
                    site.route("target", "closed")
            return
        except Exception:
            state.update(phase="quarantined")
            atomic(path, encode(state))
    # Keep retrying either incomplete local fence independently of remote availability.
    try:
        for unit in cfg["writers"]["target"]:
            command(["/usr/bin/systemctl", "mask", "--now", unit])
    finally:
        include = Path(cfg["include"])
        closed, marker = snippet(cfg, "closed")
        current = safe(include)
        check(current in (closed, snippet(cfg, "target")[0]))
        if current != closed:
            atomic(include, closed)
        else:
            try:
                closed_live = probe(request["origin"], "/_sbi_route") == marker.encode()
            except (OSError, http.client.HTTPException, ValueError):
                closed_live = False
            if closed_live:
                raise ValueError("region quarantined")
        command(["/usr/sbin/nginx", "-t"])
        command(["/usr/bin/systemctl", "restart", "nginx.service"])
        check(probe(request["origin"], "/_sbi_route") == marker.encode())
    raise ValueError("region quarantined")


def monitored(cfg, directory):
    # Reporting is isolated from the authority decisions. A Manager outage cannot fence a writer.
    event = None
    try:
        event = monitor(cfg, directory)
    finally:
        report_cfg = os.environ.get("HA_REPORT_CONFIG")
        if report_cfg and (directory / "authority.json").exists():
            state = json.loads(safe(directory / "authority.json"), object_pairs_hook=unique)
            if not event and state["phase"] in ("electing", "quarantined") and state.get("monitor"):
                site = Site(cfg, state["monitor"], directory)
                site.live("closed")
                site.units("target", False)
                event = dict(state["monitor"], route="closed")
            if event:
                script = Path(__file__).resolve().with_name("ha-region-report.py")
                command(["/usr/bin/python3", "-I", "-B", str(script), "report", "--config", report_cfg], event)


def main():
    os.umask(0o077)
    cfg = json.loads(safe(os.environ["HA_SITE_CONFIG"]), object_pairs_hook=unique)
    if sys.argv[1:] in (["--source-include"], ["--closed-include"]):
        raw = json.loads(safe(cfg["planFile"]), object_pairs_hook=unique)
        check(digest(encode(raw)) == cfg["plan"])
        route = "closed" if raw["direction"] == "region" else "source"
        check(sys.argv[1] == "--" + route + "-include")
        sys.stdout.buffer.write(snippet(cfg, route)[0])
        return
    directory = Path(cfg["authority"])
    st = directory.lstat()
    check(directory.is_absolute() and directory.resolve(strict=True) == directory and stat.S_ISDIR(st.st_mode)
          and st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700)
    fd = os.open(directory, os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if sys.argv[1:] == ["--monitor"]:
            monitored(cfg, directory)
            return
        if sys.argv[1:] == ["--restore-traffic"]:
            state = json.loads(safe(directory / "authority.json"), object_pairs_hook=unique)
            request = dict(state["monitor"], nonce=secrets.token_hex(16))
            print(encode(Site(cfg, request, directory).restore_traffic()).decode())
            return
        if sys.argv[1:] == ["--resume-switch"]:
            state = json.loads(safe(directory / "authority.json"), object_pairs_hook=unique)
            check(state["phase"] == "switching")
            request = state["intent"]
        else:
            check(not sys.argv[1:])
            request = json.loads(sys.stdin.buffer.read(65537), object_pairs_hook=unique)
        print(encode(Site(cfg, request, directory).run()).decode())
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        sys.exit("Site operation blocked. Check the authority, route, writer units and external proofs.")

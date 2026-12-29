#!/usr/bin/python3 -I
"""Drain enrolled writer services, freeze a dedicated Storage filesystem and capture a local point."""
import argparse
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import time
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


def command(args):
    return subprocess.run(args, input=b"", stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          check=True, timeout=240, env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"}).stdout


def set_units(units, enabled, change=False):
    system = "/usr/bin/systemctl"
    for unit in units:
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

ID = "[A-Za-z0-9_-]{1,128}"


def read(path):
    return json.loads(safe(path), object_pairs_hook=unique)


def manager(cfg, submit=False):
    origin = cfg["manager"]
    check(re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?", origin))
    url = urlsplit(origin)
    path = Path(cfg["sessionFile"])
    session = read(path)
    check(stat.S_IMODE(path.stat().st_mode) == 0o600)
    check(all(re.fullmatch("[a-zA-Z0-9_=-]{16,256}", session[k]) for k in ("session", "csrf")))
    headers = {"Origin": origin, "Cookie": "supabase_manager_session=" + session["session"],
               "X-CSRF-Token": session["csrf"], "Content-Type": "application/json"}
    body = encode(dict(scope="local", coordinateStorage=True)) if submit else None
    conn = http.client.HTTPSConnection(url.hostname, url.port or 443, timeout=20)
    try:
        conn.request("POST" if submit else "GET", "/api/projects/" + cfg["projectId"] + "/backups", body, headers)
        resp = conn.getresponse()
        if submit and resp.status in (400, 401, 403, 404, 409):
            return {"rejected": True}
        check(resp.status == (202 if submit else 200))
        return json.loads(resp.read(8 << 20), object_pairs_hook=unique)
    finally:
        conn.close()


def mount_info(volume):
    # A bind remount alone leaves writes through other namespaces possible.
    rows = []
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        left, right = line.split(" - ")
        fields = left.split()
        check(not fields[4].startswith(str(volume) + "/"))
        if fields[4] == str(volume):
            kind, device, options = right.split()
            check(fields[3] == "/" and kind in ("ext4", "xfs") and device.startswith("/dev/"))
            check(os.stat(device).st_rdev == volume.stat().st_dev)
            mode = set(options.split(",")) & {"ro", "rw"}
            check(len(mode) == 1 and mode.issubset(fields[5].split(",")))
            rows.append((fields[0] + ":" + fields[2], mode.pop()))
    check(len(rows) == 1)
    return rows[0]


class Capture:
    def __init__(self, cfg, directory):
        self.cfg = cfg
        self.path = directory / "capture.json"
        self.s = read(self.path) if self.path.exists() else {}
        project = Path(cfg["project"])
        check(project.resolve(strict=True) == project and re.fullmatch("/[a-zA-Z0-9._/-]+", str(project)))
        self.volume = project / "volumes/storage"
        check(self.volume.resolve(strict=True) == self.volume and self.volume not in directory.parents)
        check(re.fullmatch(ID, cfg["projectId"]))
        self.writers = cfg["units"]
        groups = ("ingress", "jobs", "storage")
        check(set(self.writers) == set(groups) and all(isinstance(self.writers[g], list) and self.writers[g] for g in groups))
        names = sum((self.writers[g] for g in groups), [])
        check(len(set(names)) == len(names) and all(re.fullmatch(r"supabase-[a-zA-Z0-9_@.-]+\.service", n) for n in names))
        self.binding = digest(encode(cfg))
        if self.s:
            check(self.s["config"] == self.binding)

    def project(self):
        meta = read(Path(self.cfg["project"]) / "project.json")
        check(meta["projectId"] == self.cfg["projectId"] and meta["slug"] == Path(self.cfg["project"]).name
              and meta["configuration"]["storage"]["backend"] == "local"
              and meta["configuration"]["services"]["storage"] is True)
        if "nodeId" in self.cfg or "slug" in self.cfg:
            node, slug = self.cfg.get("nodeId", ""), self.cfg.get("slug", "")
            check(re.fullmatch(ID, node) and re.fullmatch(ID, slug))
            name = "\0".join(("supabase-manager/v1", node, meta["projectId"], slug))
            check(Path(self.cfg["project"]).parent.name == ".node-" + node
                  and meta["slug"] == "remote-" + hashlib.sha256(name.encode()).hexdigest()[:32])
            meta["slug"] = slug
        return {k: meta[k] for k in ("slug", "revision", "projectId")}

    def save(self, phase, **values):
        self.s.update(phase=phase, **values)
        atomic(self.path, encode(self.s))

    def units(self, enable, change=False):
        groups = ["ingress", "jobs", "storage"]
        for group in (groups[::-1] if enable else groups):
            set_units(self.writers[group], enable, change)

    def mount(self, mode, change=False):
        ident, old = mount_info(self.volume)
        check(ident == self.s["mount"])
        if change and mode != old:
            command(["/usr/bin/mount", "-o", "remount," + mode, str(self.volume)])
        check(mount_info(self.volume) == (ident, mode))

    def isolated(self):
        self.mount("ro")
        self.units(False)
        check(self.project() == self.s["project"])

    def run(self, adopt=None, cancel=False):
        s = self.s
        if adopt:
            check(s.get("phase") == "submitting" and re.fullmatch(ID, adopt) and adopt not in s["prior"])
            self.isolated()
            self.job(adopt)
            self.save("waiting", operationId=adopt)
        if cancel:
            check(s.get("phase") in ("draining", "frozen"))
            self.save("restoring", result="CANCELLED")
        if not s:
            identity = self.project()
            info = manager(self.cfg)
            check(all(info[k] is True for k in ("enabled", "localPointEnabled", "storageCoordinationEnabled")))
            jobs = info["jobs"] or []
            check(all(j["status"] in ("FAILED", "CANCELLED", "SUCCEEDED") for j in jobs))
            self.units(True)
            ident, mode = mount_info(self.volume)
            check(mode == "rw")
            self.save("draining", config=self.binding, mount=ident, project=identity,
                      prior=[j["operationId"] for j in jobs])
        if s["phase"] == "draining":
            self.units(False, True)
            self.mount("ro", True)
            self.save("frozen")
        if s["phase"] == "frozen":
            self.isolated()
            self.save("submitting")
            ack = manager(self.cfg, True)
            if ack == {"rejected": True}:
                self.save("restoring", result="REJECTED")
            else:
                check(ack["projectId"] == self.cfg["projectId"] and re.fullmatch(ID, ack["operationId"])
                      and ack["operationId"] not in s["prior"])
                self.save("waiting", operationId=ack["operationId"])
        check(s["phase"] != "submitting")
        deadline = time.monotonic() + 3000
        while s["phase"] == "waiting":
            self.isolated()
            job = self.job(s["operationId"])
            status = job["status"]
            if status in ("QUEUED", "RUNNING"):
                check(time.monotonic() < deadline)
                time.sleep(3)
                continue
            check(status in ("SUCCEEDED", "FAILED", "CANCELLED"))
            if status == "SUCCEEDED":
                backup = job["backup"]
                check(backup["backupId"] == s["operationId"] and backup["scope"] == "local"
                      and backup["coordinateStorage"] is True and backup["storageLockMs"] > 0
                      and all(backup[k] == v for k, v in s["project"].items()))
            self.isolated()
            self.save("restoring", result=status)
        if s["phase"] == "restoring":
            self.mount("rw", True)
            self.units(True, True)
            self.mount("rw")
            self.units(True)
            self.save("done")
        check(s["phase"] == "done")
        return {k: s[k] for k in ("project", "operationId", "result") if k in s}

    def job(self, operation):
        jobs = [j for j in manager(self.cfg)["jobs"] if j["operationId"] == operation]
        check(len(jobs) == 1 and jobs[0]["scope"] == "local" and jobs[0]["coordinateStorage"] is True)
        return jobs[0]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument("--confirm", required=True)
    options = parser.add_mutually_exclusive_group()
    options.add_argument("--adopt")
    options.add_argument("--cancel-before-submit", action="store_true")
    args = parser.parse_args()
    check(os.geteuid() == 0 and sys.platform == "linux")
    os.umask(0o077)
    cfg = read(args.config)
    check(cfg["projectId"] == args.confirm)
    directory = Path(cfg["state"])
    check(directory.resolve(strict=True) == directory and directory.stat().st_uid == 0
          and stat.S_IMODE(directory.stat().st_mode) == 0o700)
    fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        project_fd = os.open(cfg["project"], os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            fcntl.flock(project_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            result = Capture(cfg, directory).run(args.adopt, args.cancel_before_submit)
        finally:
            os.close(project_fd)
        print(encode(result).decode())
        if result["result"] != "SUCCEEDED":
            sys.exit(1)
    finally:
        os.close(fd)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        sys.exit("Capture not confirmed. Inspect capture.json and Manager before reopening writers.")

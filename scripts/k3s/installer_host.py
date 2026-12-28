"""Shared local primitives for the Installer upgrade kit. No network control API."""
import base64
import contextlib
import fcntl
import hashlib
import hmac
import json
import os
from pathlib import Path
import platform
import re
import shutil
import stat
import subprocess
import tempfile
import time


class Stop(Exception):
    """Only fixed, operator-safe explanations may be shown to the caller."""


def need(ok, message):
    if not ok:
        raise Stop(message)


def unique(pairs):
    result = dict(pairs)
    need(len(result) == len(pairs), "duplicate configuration field")
    return result


def decode(value):
    return json.loads(value, object_pairs_hook=unique)


def encode(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def digest(obj):
    return sha(encode(obj))


def file_sha(path):
    h = hashlib.sha256()
    with path.open("rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def trusted(path, *, directory=False, private=False):
    p = Path(path)
    need(p.is_absolute() and p.resolve(strict=True) == p, "absolute unlinked path required")
    info = p.lstat()
    need((stat.S_ISDIR if directory else stat.S_ISREG)(info.st_mode) and (directory or info.st_nlink==1)
         and not info.st_uid and not info.st_mode & (0o077 if private else 0o022)
         and all(not d.stat().st_uid and not d.stat().st_mode & 0o022 for d in p.parents),
         "untrusted file, directory or permissions")
    return p


def secret(path):
    p = trusted(path, private=True)
    need(p.stat().st_size <= 128, "invalid key length")
    text = p.read_bytes().removesuffix(b"\n")
    raw = base64.b64decode(text, validate=True)
    need(len(raw) == 32 and any(raw) and base64.b64encode(raw) == text, "invalid key")
    return text


def sync_dir(parent):
    fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def publish(path, data, mode=0o600):
    # No replace on creation, including a dangling symlink.
    with tempfile.NamedTemporaryFile(dir=path.parent) as f:
        f.write(data)
        f.flush()
        os.fchmod(f.fileno(), mode)
        os.fsync(f.fileno())
        os.link(f.name, path)
    sync_dir(path.parent)


def absent(p):
    return not os.path.lexists(p)


def bound_process(db, pid):
    """The running Manager must own the inspected catalog and its exclusive lease."""
    lock = Path(str(db)+".worker.lock")
    infos = [p.lstat() for p in (db,lock)]
    need(pid>1 and all(stat.S_ISREG(s.st_mode) and s.st_nlink==1 for s in infos),
         "invalid Manager lease or catalog")
    open_files = set()
    for descriptor in (Path("/proc")/str(pid)/"fd").iterdir():
        try:
            info=descriptor.stat()
        except FileNotFoundError:
            continue
        open_files.add((info.st_dev,info.st_ino))
    need(all((s.st_dev,s.st_ino) in open_files for s in infos),
         "Manager process is using a different volume")
    fd=os.open(lock,os.O_RDONLY|os.O_NOFOLLOW)
    try:
        need(os.path.samestat(infos[1],os.fstat(fd)), "Manager lease was replaced")
        try:
            fcntl.flock(fd,fcntl.LOCK_SH|fcntl.LOCK_NB)
        except BlockingIOError:
            return
        raise Stop("running Manager does not hold its exclusive lease")
    finally:
        os.close(fd)


def wait_for(check, error, timeout=90):
    end = time.monotonic() + timeout
    while not check():
        need(time.monotonic() < end, error)
        time.sleep(0.4)


def command(args, label, *, env=None, data=b"", timeout=90, cwd="/"):
    # Never forward a rendered Compose file, environment, unit output or SQL.
    try:
        result = subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                cwd=cwd, env=env, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
        raise Stop(label + " failed or timed out, check actual state before continuing") from None
    need(result.returncode == 0, label + " rejected or failed")
    return result.stdout


def manager_environment(env, db):
    # Never feed a service PATH, loader settings, or Docker overrides to a
    # host process. Include negative selectors so checks cannot be bypassed.
    names = {"MASTER_ENCRYPTION_KEY","FUNCTION_UPLOAD_SPOOL_DIR","SECURE_COOKIES","PUBLIC_ORIGIN",
             "PORT_RANGE_START","PORT_RANGE_END","CLUSTER_PROJECT_BINDING_FILE","K3S_SOCIAL_BINDING_FILE",
             "HA_SOCIAL_SERVER_ID","PROVISIONER_URL","PROVISIONER_TOKEN","SBI_ALERT_HEARTBEAT",
             "SBI_ALERT_WEBHOOK","SBI_ALERT_SIGNING_KEY","SBI_REQUIRE_ADMIN_MFA","SBI_EXPECT_EXISTING_MANAGER",
             "MANAGER_RELOCATABLE","MANAGER_VOLUME_ID","MANAGER_PROJECT_ONLY","MANAGER_MODE",
             "MANAGER_LISTEN_ADDR","MANAGER_BACKUP_SCHEDULE","SBI_PRESERVED_STOPPED"}
    need(not env.get("MANAGER_FAILOVER") and not env.get("WEB_DIST_PATH"),
         "unsupported Manager service layout")
    return dict({k: v for k,v in env.items() if k in names}, MANAGER_DATABASE_PATH=str(db))


def verify_kit(kit, expected):
    system = platform.machine()
    arch = {"x86_64":"amd64", "aarch64":"arm64"}.get(system)
    need(arch and platform.system() == "Linux", "unsupported host platform")
    trusted(kit, directory=True)
    sums = trusted(kit/"SHA256SUMS").read_bytes()
    need(sha(sums) == expected, "untrusted kit manifest")
    entries = {}
    for line in sums.decode().splitlines():
        checksum, name = line.split("  ", 1)
        need(re.fullmatch("[a-f0-9]{64}", checksum) and name not in entries and
             not name.startswith("/") and ".." not in Path(name).parts and str(Path(name)) == name,
             "unsafe kit member")
        entries[name] = checksum
    required = {"bin/manager", "bin/provisioner", "release.json", "scripts/k3s/installer_upgrade.py",
                "scripts/k3s/installer_host.py", "scripts/k3s/installer_compose.py",
                "scripts/k3s/installer_source.py", "scripts/k3s/installer_recovery.py", "scripts/k3s/installer_history.py",
                "scripts/k3s/installer_standard.py","scripts/k3s/installer_units.py","scripts/k3s/standard_config.py",
                "scripts/k3s/installer_preserve.py","scripts/k3s/installer_layout.py","scripts/k3s/standard_credentials.py",
                "scripts/k3s/v3_docker_drill.py","scripts/k3s/v3_docker_channel.py","scripts/k3s/v3_docker_runtime.py"}
    need(required <= entries.keys(), "incomplete kit")
    seen = set()
    for p in kit.rglob("*"):
        need(not p.is_symlink(), "linked kit member")
        if p.is_dir():
            trusted(p, directory=True)
            continue
        name = p.relative_to(kit).as_posix()
        if name == "SHA256SUMS":
            continue
        need(name in entries and file_sha(trusted(p)) == entries[name], "unexpected or changed kit file")
        seen.add(name)
    need(seen == entries.keys(), "kit member missing")
    doc = decode((kit/"release.json").read_bytes())
    if "projectControl" in doc:
        import project_control
        need(type(doc["projectControl"]) is int and doc["projectControl"]==1 and
             doc.get("workerRelease")==1 and
             {"scripts/k3s/"+name+".py" for name in (*project_control.MODULES,"installer_control")} <= seen,
             "incomplete project server and guard release")
    if "workerRelease" in doc:
        need(doc["workerRelease"]==1 and doc.get("realtimeRecovery")==1 and
             "scripts/k3s/worker_release.py" in seen,"missing Worker release verifier")
    if "realtimeRecovery" in doc:
        need(doc["realtimeRecovery"]==1 and doc.get("controlledServices")==1 and
             "scripts/k3s/worker_realtime.py" in seen,"missing Realtime recovery worker")
    if "controlledServices" in doc:
        need(doc["controlledServices"]==1 and doc.get("inventoryProtocol")==2 and
             {"scripts/k3s/worker_services.py","scripts/k3s/standard_airgap/sources.lock"} <= seen,
             "missing controlled service executor")
    if "inventoryProtocol" in doc:
        need(type(doc["inventoryProtocol"]) is int and doc["inventoryProtocol"] in (1,2) and
             {"scripts/k3s/installer_worker.py","scripts/k3s/worker_inventory.py",
              "scripts/k3s/worker_guard.py"} <= seen,"incomplete project Worker protocol")
        if doc["inventoryProtocol"]==2:
            need({"scripts/k3s/worker_executor.py","scripts/k3s/worker_ledger.py",
                  "scripts/k3s/worker_change.py"} <= seen,"missing controlled Worker executor")
    need(doc["runtimeUpgrade"] is False and doc["platform"] == "linux/"+arch and
         doc["sourceSchema"] == 64 and doc["managerSchema"] == 68 and
         re.fullmatch("[a-f0-9]{40}",doc["commit"]), "wrong release or catalog versions")
    for exe in ("manager","provisioner"):
        p = kit/"bin"/exe
        with p.open("rb") as f:
            header = f.read(20)
        need(os.access(p,os.X_OK) and header[:6] == b"\x7fELF\x02\x01" and
             header[18:20] == {"amd64":b">\0","arm64":b"\xb7\0"}[arch], "wrong binary")
    return doc


@contextlib.contextmanager
def serialized():
    # A stable, local, nonblocking lock across kit versions and profile names.
    path = Path("/run/sbi-installer-upgrade.lock")
    fd = os.open(path, os.O_CREAT | os.O_NOFOLLOW | os.O_RDWR, 0o600)
    try:
        info = os.fstat(fd)
        need(stat.S_ISREG(info.st_mode) and not info.st_uid and not info.st_mode & 0o077,
             "wrong upgrade lock owner")
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield
    finally:
        os.close(fd)


class Host:
    def __init__(self, kit, manifest, profile):
        self.kit = kit
        self.manifest = manifest
        self.release = verify_kit(kit,manifest)
        self.profile = trusted(profile,private=True)
        self.cfg = cfg = decode(self.profile.read_bytes())
        fields = {"state","masterFile","recoveryKeyFile","recovery"}
        need(set(cfg)-fields in ({"compose"},{"standard"},{"standard","previousAttempt"}) and fields <= cfg.keys(),
             "expected exactly one deployment target")
        if "previousAttempt" in cfg:
            prior=cfg["previousAttempt"]
            need(type(prior)==dict and set(prior)=={"kit","manifest","profile","receiptSHA256"} and
                 all(isinstance(v,str) for v in prior.values()) and
                 all(re.fullmatch("[a-f0-9]{64}",prior[k]) for k in ("manifest","receiptSHA256")),
                 "expected a pinned previous upgrade attempt")
        self.kind = "compose" if "compose" in cfg else "standard"
        self.target = cfg[self.kind]
        self.state = Path(cfg["state"])
        trusted(self.state.parent,directory=True)
        need(re.fullmatch("[A-Za-z0-9_.-]{1,96}",self.state.name) and self.state.name not in (".","..")
             and kit not in self.state.parents, "dedicated external state directory required")
        self.master = secret(cfg["masterFile"])
        self.recovery = secret(cfg["recoveryKeyFile"])
        need(not hmac.compare_digest(self.master,self.recovery), "independent recovery key required")
        self.binding = digest(dict(profile=cfg,release=manifest,path=str(kit),machine=file_sha(Path("/etc/machine-id")),
                                   recovery=sha(self.recovery)))
        self.journal = {}

    def check_recovery(self, now, fresh, runtime=None):
        import installer_recovery
        seal=installer_recovery.check(self,now,fresh,runtime)
        need(seal==self.journal.get("recoveryDigest",seal) and seal==getattr(self,"recovery_digest",seal),
             "recovery artifacts or keys changed")
        self.recovery_digest=seal
        return seal

    def check_inputs(self):
        need(decode(trusted(self.profile,private=True).read_bytes())==self.cfg and
             hmac.compare_digest(secret(self.cfg["masterFile"]), self.master) and
             hmac.compare_digest(secret(self.cfg["recoveryKeyFile"]), self.recovery),
             "reviewed configuration or escrow material changed")
        self.check_recovery(time.time(),not self.journal)

    def mac(self,value):
        return hmac.digest(self.master,b"sbi/installer-host/v1\0"+encode(value),"sha256").hex()

    def read(self):
        trusted(self.state,directory=True,private=True)
        row = decode(trusted(self.state/"receipt.json",private=True).read_bytes())
        value = row["record"]
        need(hmac.compare_digest(row["mac"],self.mac(value)) and value["binding"]==self.binding,
             "journal identity changed")
        return value

    def save(self, phase, **more):
        path = self.state/"receipt.json"
        record = dict(self.journal,phase=phase,binding=self.binding,at=int(time.time()),**more)
        payload = encode(dict(record=record,mac=self.mac(record)))
        if not self.journal:
            self.state.mkdir(mode=0o700)
            sync_dir(self.state.parent)
            publish(path,payload)
        else:
            need(self.read()==self.journal,"journal changed")
            pending = self.state/"receipt.next"
            publish(pending,payload)
            os.replace(pending,path)
            sync_dir(self.state)
        self.journal=record

    def inspect(self, db, env, schema):
        need(hmac.compare_digest(self.master,env["MASTER_ENCRYPTION_KEY"].encode()),
             "configured and escrowed master keys disagree")
        settings = manager_environment(env, db)
        report = decode(command([self.kit/"bin/manager","inspect-upgrade"],
            "read-only catalog and credentials", env=settings, data=self.master))
        need(report["schema"]==schema and report["mode"]==("standalone" if self.kind=="compose" else "cluster"),
             "wrong Manager mode or schema")
        return report

    def capacity(self, db):
        size = db.stat().st_size
        wal = Path(str(db)+"-wal")
        if wal.exists():
            size+=wal.stat().st_size
        for directory in (db.parent,self.state.parent,Path(tempfile.gettempdir())):
            need(shutil.disk_usage(directory).free >= 10*size+(64<<20), "insufficient staging space")

    def backup(self, db, schema):
        dest=self.state/("manager-"+str(schema)+".enc")
        with archive_check(self.kit,db,dest,self.master,self.recovery) as (info,_):
            need(info["isolated"] is True and info["unfinishedOperations"]==0 and info["schemaVersion"]==schema,
                 "unexpected recovery contents")
        return file_sha(dest)


@contextlib.contextmanager
def archive_check(kit, db, dest, master, recovery):
    """Always authenticate an encrypted snapshot by restoring it in isolation.

    The caller checks the exact expected inventory. A pre-repair snapshot
    with unfinished history can never serve as an upgrade recovery point.
    """
    env=dict(PATH=os.environ["PATH"],MANAGER_DATABASE_PATH=str(db),
             MASTER_ENCRYPTION_KEY=master.decode())
    exe=kit/"bin/manager"
    command([exe,"backup-control-plane",dest],"encrypted Manager backup",env=env,data=recovery,timeout=300)
    sync_dir(dest.parent)
    with tempfile.TemporaryDirectory(dir=dest.parent) as tmp:
        restored=Path(tmp)/"isolated"
        command([exe,"restore-control-plane",dest,restored],"isolated Manager archive verification",
                env=env,data=recovery,timeout=300)
        yield decode((restored/"inventory.json").read_bytes()),restored/"manager.db"

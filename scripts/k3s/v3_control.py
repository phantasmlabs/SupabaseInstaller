"""Off-host, pull-only V3 embedded-etcd escrow and disposable recovery."""
import argparse
import base64
import fcntl
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import shutil
import subprocess
import sys
import tempfile
import time

from compute import require, unique
import compute_nodes
import starter_evolve
import v3_archive as archive
import v3_joint_assets as assets
import v3_recovery as recovery

SERVER = "/var/lib/rancher/k3s/server"
PARTS = ("snapshot", "token")


def run(argv, *, src=None, dst=None, timeout=300):
    p = subprocess.run(argv, stdin=src or subprocess.DEVNULL, stdout=dst or subprocess.PIPE,
                       stderr=subprocess.DEVNULL, timeout=timeout)
    require(p.returncode == 0, "command failed")
    return p.stdout


def ssh(cfg):
    host = cfg["host"]
    require(re.fullmatch(r"root@[a-zA-Z0-9][a-zA-Z0-9.-]*", host), "invalid SSH endpoint")
    prefix = ["ssh", "-F", "/dev/null", "-T", "-oBatchMode=yes", "-oIdentitiesOnly=yes",
              "-oStrictHostKeyChecking=yes", "-oGlobalKnownHostsFile=/dev/null",
              "-oUserKnownHostsFile=" + str(assets.private(Path(cfg["knownHosts"]))),
              "-i", str(assets.private(Path(cfg["identityFile"]))), host]
    def remote(*args, **kw):
        command = ["env", "-i", "PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/root", *args]
        return run(prefix + [shlex.join(command)], **kw)
    return remote


def digest(data):
    return hashlib.sha256(data).hexdigest()


def token_bytes(data):
    require(re.fullmatch(rb"K10[0-9a-f]{64}::server:[!-~]{1,4000}\n?", data), "invalid server token")
    return data


def identity(remote, record):
    def call(*args):
        return remote("kubectl", "--kubeconfig=/etc/rancher/k3s/k3s.yaml", "-n", record["namespace"], *args)

    recovery.check(call, record)
    key = json.loads(call("get", "secret/" + record["name"] + "-pg-keys", "-o", "json"))
    require(key["metadata"]["uid"] == record["keysUID"] and key["data"], "key conflict")
    require(call("get", "--raw=/readyz").strip() == b"ok", "API not ready")
    layout = record["identity"]
    if layout.get("starterRole"):
        inventory = starter_evolve.checked_voters(call, layout, record["operation"], allow_pair=True)
    else:
        inventory = {n["name"]:(n, obj) for n, obj in compute_nodes._inventory(call)}
    members = {}
    for name, (node, obj) in inventory.items():
        m = obj["metadata"]
        if "node-role.kubernetes.io/etcd" in m["labels"]:
            member = m["annotations"]["etcd.k3s.cattle.io/node-name"]
            require(member and not m.get("deletionTimestamp"), "invalid etcd member")
            members[name] = [node["uid"], member, node["ip"]]
    for pin in [layout["db"], layout["app"], *layout.get("replicas", []), *layout.get("readers", [])]:
        node = inventory[pin["name"]][0]
        require(node["uid"] == pin["uid"] and ("ip" not in pin or node["ip"] == pin["ip"]),
                "registered node replaced")
    require(members, "embedded etcd required")
    version = remote("k3s", "--version").decode().split()[2]
    require(json.loads(call("get", "--raw=/version"))["gitVersion"] == version, "version mismatch")
    binary = remote("sh", "-ec", 'sha256sum "$(command -v k3s)"').split()[0].decode()
    return dict(project=recovery.bind(record), members=members, version=version, binary=binary,
                keys=digest(assets.encoded(key["data"])))


def inspect(remote, record):
    result = identity(remote, record)
    token = token_bytes(remote("sh", "-ec", f'cd {SERVER}; test -d db/etcd/member; '
                               'test ! -L token; test "$(stat -c %a token)" = 600; cat token'))
    ca = remote("sha256sum", SERVER + "/tls/server-ca.crt").split()[0]
    require(token[3:67] == ca, "CA mismatch")
    return dict(result, token=digest(token)), token


def pull(remote, path):
    # No wildcard deletes or pruning of the server's own scheduled snapshots.
    name = "sbi-" + secrets.token_hex(16)
    remote("k3s", "etcd-snapshot", "save", "--s3=false", "--name", name)
    script = f'cd {SERVER}/db/snapshots; set -- {name}-*; test "$#" = 1; ' \
             'test -f "$1"; test ! -L "$1"; test "$(stat -c %a "$1")" = 600; '
    before = remote("sh", "-ec", script + 'sha256sum "$1"').split()[0].decode()
    with path.open("xb") as out:
        remote("sh", "-ec", script + 'cat "$1"', dst=out)
    require(path.stat().st_size and archive._digest(path) == before, "snapshot transfer mismatch")
    return script, before


def directory(value):
    path = Path(value)
    require(path.is_absolute() and path.resolve(strict=True) == path, "invalid directory")
    archive._private(path, True)
    return path


def keys(cfg):
    raw = [base64.b64decode(assets.private(Path(cfg[p + "Key"])).read_bytes().removesuffix(b"\n"),
                            validate=True) for p in PARTS]
    require(len(set(raw)) == 2 and all(len(k) == 32 and any(k) for k in raw), "independent keys required")
    return dict(zip(PARTS, raw))


def crypt(cfg, secret, label, src, dst, seal):
    derived = hmac.digest(secret, b"sbi/control/v1/" + label.encode(), "sha256")
    with dst.open("xb") as out:
        assets.manager(cfg["manager"], "joint-seal" if seal else "joint-open", derived,
                       assets.private(src), output=out)
        out.flush()
        os.fsync(out.fileno())


def receipt(pins, key, bundle):
    directory(bundle)
    require({p.name for p in bundle.iterdir()} == {*PARTS, "receipt"}, "unexpected bundle contents")
    meta = json.loads(assets.private(bundle / "receipt").read_bytes(), object_pairs_hook=unique)
    mac = meta.pop("mac")
    require(hmac.compare_digest(mac, hmac.digest(key["snapshot"], assets.encoded(meta), "sha256").hex())
            and meta["identity"] == pins and meta["format"] == "sbi-control-1", "receipt conflict")
    return meta


def unpack(cfg, pins, key, bundle, dest):
    meta = receipt(pins, key, bundle)
    for part in PARTS:
        require(archive._digest(bundle / part) == meta[part], "ciphertext changed")
        crypt(cfg, key[part], meta["id"] + "/" + part, bundle / part, dest / part, False)
        require(archive._digest(dest / part) == meta["plain"][part], "payload mismatch")
    require(digest(token_bytes((dest / "token").read_bytes())) == pins["token"], "token mismatch")
    return meta["id"]


def backup(cfg, pins, key, repo, work, remote, record):
    live, token = inspect(remote, record)
    require(live == pins, "source identity conflict")
    stamp = str(int(time.time())) + "-" + secrets.token_hex(16)
    (work / "token").write_bytes(token)
    script, source_hash = pull(remote, work / "snapshot")
    require(inspect(remote, record)[0] == pins, "source changed during snapshot")
    meta = dict(format="sbi-control-1", id=stamp, identity=pins, plain={})
    with tempfile.TemporaryDirectory(dir=repo) as tmp:
        bundle = Path(tmp)
        for part in PARTS:
            meta["plain"][part] = archive._digest(work / part)
            crypt(cfg, key[part], stamp + "/" + part, work / part, bundle / part, True)
            meta[part] = archive._digest(bundle / part)
        meta["mac"] = hmac.digest(key["snapshot"], assets.encoded(meta), "sha256").hex()
        with (bundle / "receipt").open("xb") as out:
            out.write(assets.encoded(meta))
            out.flush()
            os.fsync(out.fileno())
        (work / "check").mkdir()
        require(unpack(cfg, pins, key, bundle, work / "check") == stamp, "readback mismatch")
        for path in (bundle, repo):
            fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(fd)
            finally:
                os.close(fd)
            if path == bundle:
                bundle.rename(repo / stamp)
    # Remove only this run's verified on-demand copy after durable escrow.
    remote("sh", "-ec", script + 'test "$(sha256sum "$1" | cut -c1-64)" = ' + source_hash + '; rm "$1"')
    return stamp


def drill(image, pins, work, record):
    require(re.fullmatch("sha256:[a-f0-9]{64}", image), "pin a local K3s image ID")
    # No veth, host mounts, socket, published ports, agent, or workload controllers.
    cid = run(["docker", "run", "-d", "--rm", "--pull=never", "--network=none", "--log-driver=none",
               "--cap-add=NET_ADMIN", "--entrypoint=sh", image, "-ec",
               "ip link add dr0 type dummy; ip addr add 192.0.2.2/32 dev dr0; "
               "ip link set dr0 up; ip route add default dev dr0; exec sleep 1800"]).decode().strip()
    require(re.fullmatch("[a-f0-9]{64}", cid), "invalid recovery container")
    try:
        def local(*args, **kw):
            return run(["docker", "exec", "-i", cid, *args], **kw)

        require(local("sha256sum", "/bin/k3s").split()[0].decode() == pins["binary"],
                "wrong recovery image")
        for part in PARTS:
            with (work / part).open("rb") as f:
                local("sh", "-ec", "umask 077; cat > /tmp/" + part, src=f)
            require(local("sha256sum", "/tmp/" + part).split()[0].decode() == archive._digest(work / part),
                    "recovery transfer mismatch")
        local("sh", "-ec", f"umask 077; mkdir -p {SERVER}; cp /tmp/token {SERVER}/token")
        server = ["k3s", "server", "--disable-agent", "--disable-controller-manager",
                  "--disable-scheduler", "--disable-cloud-controller", "--disable-network-policy",
                  "--disable=traefik,servicelb,metrics-server,local-storage,coredns",
                  "--egress-selector-mode=disabled", "--node-name=sbi-dr", "--node-ip=192.0.2.2",
                  "--token-file=/tmp/token"]
        local(*server, "--cluster-reset", "--cluster-reset-restore-path=/tmp/snapshot")
        run(["docker", "exec", "-d", cid, *server])
        for _ in range(60):
            try:
                if local("kubectl", "get", "--raw=/readyz", "--request-timeout=2s").strip() == b"ok":
                    break
            except ValueError:
                pass
            time.sleep(1)
        else:
            raise ValueError("isolated API unavailable")
        require(identity(local, record) == {k:v for k,v in pins.items() if k != "token"},
                "restored identity conflict")
    finally:
        run(["docker", "rm", "-fv", cid])


def status(repo, days, minimum):
    require(type(days) is int and days >= 1 and type(minimum) is int and minimum > 0, "invalid retention")
    now = time.time()
    points = sorted(p.name for p in repo.iterdir() if re.fullmatch("[0-9]{10}-[a-f0-9]{32}", p.name))
    free = shutil.disk_usage(repo).free
    return dict(freeBytes=free, lowSpace=free < minimum, count=len(points),
                stale=not points or now - int(points[-1][:10]) > 86400,
                outsideWindow=[s for s in points if now - int(s[:10]) > days * 86400])


def main(argv, transport=None):
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=["inspect", "backup", "status", "verify", "restore"])
    parser.add_argument("--config", type=Path, required=True)
    parser.add_argument("--point")
    a = parser.parse_args(argv)
    os.umask(0o077)
    stage = "configuration"
    try:
        cfg = json.loads(assets.private(a.config).read_bytes(), object_pairs_hook=unique)
        if a.action == "inspect":
            stage = "source inspection"
            print(json.dumps(inspect(transport or ssh(cfg), recovery.snapshot(cfg["state"]))[0], sort_keys=True))
            return 0
        repo = directory(cfg["repo"])
        health = status(repo, cfg["retentionDays"], cfg["minFreeBytes"])
        stage = "offline identity"
        record = recovery.snapshot(cfg["state"])
        pins = cfg["pins"]
        require(recovery.bind(record) == pins["project"], "wrong offline journal")
        key = keys(cfg)
        for name in ("snapshotKey", "tokenKey", "state", "identityFile"):
            if name in cfg:
                require(repo not in Path(cfg[name]).resolve().parents, "secret in vault")
        if a.action in ("backup", "status"):
            stage = "vault receipts"
            for point in repo.iterdir():
                if re.fullmatch("[0-9]{10}-[a-f0-9]{32}", point.name):
                    require(receipt(pins, key, point)["id"] == point.name, "foreign point")
        if a.action == "status":
            print(json.dumps(health))
            return int(health["lowSpace"] or health["stale"])
        require(Path(cfg["manager"]).is_absolute(), "absolute Manager path required")
        stage = "private staging"
        scratch = directory(cfg["scratch"])
        require(repo not in [scratch, *scratch.parents], "plaintext staging inside vault")
        with os.fdopen(os.open(repo / ".lock", os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW, 0o600), "wb") as lock, \
                tempfile.TemporaryDirectory(dir=scratch) as tmp:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            work = Path(tmp)
            if a.action == "backup":
                stage = "capacity"
                require(not health["lowSpace"], "vault below capacity threshold")
                stage = "source validation and escrow"
                point = backup(cfg, pins, key, repo, work, transport or ssh(cfg), record)
            else:
                stage = "receipt and payload authentication"
                point = a.point
                require(point and re.fullmatch("[0-9]{10}-[a-f0-9]{32}", point), "explicit point required")
                require(unpack(cfg, pins, key, repo / point, work) == point, "point mismatch")
                if a.action == "restore":
                    stage = "isolated K3s restore and identity verification"
                    drill(cfg["image"], pins, work, record)
            print(json.dumps(dict(action=a.action, point=point)))
            return 0
    except (ValueError, KeyError, OSError, TypeError, IndexError, RuntimeError, subprocess.SubprocessError):
        print("Control recovery stopped during " + stage, file=sys.stderr)
        return 1

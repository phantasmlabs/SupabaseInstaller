#!/usr/bin/python3 -I
"""Regional PG topology controller and independent, SSH-bound etcd witness."""
import argparse
import base64
import hashlib
import importlib.util
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import ssl
import stat
import subprocess
import sys
import time
from urllib.parse import urlsplit

HERE = Path(__file__).resolve()
HEX = "[a-f0-9]{64}"
TTL = 180


def check(ok):
    if not ok:
        raise ValueError("invalid enrollment, topology or authority")


def unique(pairs):
    check(len(dict(pairs)) == len(pairs))
    return dict(pairs)


def parse(raw):
    result = json.loads(raw, object_pairs_hook=unique)
    check(type(result) is dict)
    return result


def encode(value):
    return json.dumps(value, separators=(",", ":"), sort_keys=True, allow_nan=False).encode()


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def read(name, private=False):
    path = Path(name)
    st = path.lstat()
    check(path.is_absolute() and path.resolve(strict=True) == path and stat.S_ISREG(st.st_mode)
          and st.st_uid in (0, os.geteuid()) and st.st_nlink == 1
          and not st.st_mode & (0o077 if private else 0o022) and st.st_size <= 2**20)
    return path.read_bytes()


def run(args, payload=None, timeout=30):
    p = subprocess.run(args, input=encode(payload) if payload else b"", stdout=subprocess.PIPE,
                       stderr=subprocess.DEVNULL, timeout=timeout, check=True,
                       env={"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": "/root", "LC_ALL": "C"})
    return p.stdout


def b64(raw):
    return base64.b64encode(raw).decode()


def rpc(cfg, path, body):
    address = urlsplit(cfg["endpoint"])
    check(address.scheme == "https" and address.hostname and not address.username and
          cfg["endpoint"] == "https://" + address.netloc)
    read(cfg["ca"])
    read(cfg["cert"])
    read(cfg["key"], True)
    tls = ssl.create_default_context(cafile=cfg["ca"])
    tls.load_cert_chain(cfg["cert"], cfg["key"])
    client = http.client.HTTPSConnection(address.hostname, address.port or 2379, context=tls, timeout=4)
    try:
        client.request("POST", "/v3/" + path, encode(body), {"Content-Type": "application/json"})
        reply = client.getresponse()
        check(reply.status == 200)
        result = parse(reply.read(65537))
        check(result["header"]["cluster_id"] == cfg["clusterId"] and "error" not in result)
        return result
    finally:
        client.close()


def witness(cfg, request, call=run, api=rpc):
    """One owner per project. Expired or revoked attempts can never be rearmed."""
    op, ident = request["op"], request["identity"]
    check(op in ("arm", "renew", "inspect", "stop", "elect") and re.fullmatch("[a-f0-9]{32}", request["nonce"]))
    check(set(ident) == {"attempt", "fence", "controller", "witness", "projectId", "systemId",
                         "manifestSHA256", "rebuildSHA256", "clusterId"})
    check(set(cfg["enrollment"]) == set(ident) - {"attempt", "fence"} and
          all(ident[k] == v for k, v in cfg["enrollment"].items()) and cfg["clusterId"] == ident["clusterId"])
    check(re.fullmatch("[a-zA-Z0-9_-]{1,128}", ident["projectId"]) and
          re.fullmatch("[a-f0-9]{32}", ident["attempt"]) and re.fullmatch("[a-zA-Z0-9_-]{1,128}", ident["fence"]))
    if op != "stop":
        challenge = dict(ident, nonce=secrets.token_hex(32))
        if "proofSSH" in cfg:
            check("proof" not in cfg and "proofSHA256" not in cfg)
            command = ssh_command(cfg["proofSSH"]) + [
                "/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/ha-guard.py --proof"]
        else:
            check(digest(read(cfg["proof"])) == cfg["proofSHA256"])
            command = [cfg["proof"]]
        evidence = parse(call(command, challenge, timeout=45))
        check(all(evidence.get(k) == v for k, v in challenge.items()) and
              all(evidence.get(k) is True for k in ("exclusive", "externalFence", "oldRegionDenied")))
    prefix = "/supabase/region/" + ident["projectId"] + "/"
    owner, live, used = [b64((prefix + k).encode()) for k in ("owner", "live", "used/" + ident["attempt"])]
    value = b64(encode(ident))
    def txn(compare, actions):
        return api(cfg, "kv/txn", {"compare": compare, "success": actions})
    def missing(k):
        return dict(key=k, result="EQUAL", target="VERSION", version="0")
    def same(k):
        return dict(key=k, result="EQUAL", target="VALUE", value=value)
    def put(k, **extra):
        return {"request_put": dict(key=k, value=value, **extra)}
    def grant():
        lease = api(cfg, "lease/grant", {"TTL": str(TTL)})
        check(int(lease["ID"]) != 0 and int(lease["TTL"]) >= TTL)
        return put(live, lease=lease["ID"])
    election = b64((prefix + "election/" + ident["attempt"]).encode())
    if op == "elect":
        primary = request["primary"]
        check(primary in ("B", "C") and re.fullmatch("[1-9][0-9]{0,19}", request["term"]))
        chosen = b64(encode(dict(identity=ident, primary=primary)))
        conditions = [same(owner), same(live), same(used),
                      dict(key=owner, result="EQUAL", target="CREATE", create_revision=request["term"])]
        txn([*conditions, missing(election)], [{"request_put": dict(key=election, value=chosen)}, grant()])
        reply = txn([*conditions, dict(key=election, result="EQUAL", target="VALUE", value=chosen)],
                    [{"request_range": {"key": k}} for k in (owner, election)])
        check(reply.get("succeeded") is True)
        term, epoch = [r["response_range"]["kvs"][0]["create_revision"] for r in reply["responses"]]
        check(term == request["term"] and re.fullmatch("[1-9][0-9]{0,19}", epoch) and int(epoch) > int(term))
        return dict(request, writerEpoch=epoch)
    conditions = [same(owner), same(live), same(used)]
    if op != "stop":
        primary = request.get("primary", "A")
        if primary in ("B", "C"):
            chosen = b64(encode(dict(identity=ident, primary=primary)))
            conditions.extend([dict(key=election, result="EQUAL", target="VALUE", value=chosen),
                               dict(key=election, result="EQUAL", target="CREATE",
                                    create_revision=request["writerEpoch"])])
        elif primary == "A":
            conditions.append(missing(election))
        else:
            check(op == "inspect" and primary is None)
    if op == "arm":
        txn([missing(owner), missing(live), missing(used), missing(election)], [put(owner), put(used), grant()])
    if op == "renew":
        check(txn(conditions, [grant()]).get("succeeded") is True)
    if op == "stop":
        # Revoke only this exact identity. Keep the attempt tombstone across repeated stops.
        txn([same(owner), same(used)], [{"request_delete_range": {"key": k}} for k in (owner, live)])
        txn([missing(owner), missing(used)], [put(used)])
        response = txn([missing(owner), missing(live), same(used)], [{"request_range": {"key": used}}])
    else:
        response = txn(conditions, [{"request_range": {"key": owner}}])
    check(response.get("succeeded") is True)
    term = response["responses"][0]["response_range"]["kvs"][0]["create_revision"]
    check(re.fullmatch("[1-9][0-9]{0,19}", term))
    return dict(request, term=term)


def ssh_command(cfg):
    check(re.fullmatch("[a-z_][a-z0-9_-]*@[A-Za-z0-9][a-zA-Z0-9.-]*", cfg["ssh"]))
    read(cfg["sshKey"], True)
    check(re.fullmatch("/[a-zA-Z0-9_./-]+", cfg["knownHosts"]) and read(cfg["knownHosts"]))
    return ["/usr/bin/ssh", "-F", "/dev/null", "-T", "-oBatchMode=yes", "-oIdentitiesOnly=yes",
            "-oStrictHostKeyChecking=yes", "-oGlobalKnownHostsFile=/dev/null", "-oClearAllForwardings=yes",
            "-oUserKnownHostsFile=" + cfg["knownHosts"], "-oConnectTimeout=5",
            "-i", cfg["sshKey"], cfg["ssh"]]


def remote(cfg, req):
    return parse(run(ssh_command(cfg), req, timeout=65))


def topology(args, cfg):
    path = HERE.with_name("ha-rebuild.py")
    check(digest(read(cfg["rebuildConfig"])) == cfg["rebuildSHA256"])
    return parse(run([sys.executable, "-I", "-B", str(path), "inspect", "--config", cfg["rebuildConfig"],
                      "--recovery", str(args.recovery), "--attempt", args.attempt, "--fence", args.fence,
                      "--manifest-sha256", args.manifest_sha256], timeout=45))


def reconcile(args, cfg, authorize, engine=None):
    path = HERE.with_name("ha-rebuild.py")
    check(digest(read(cfg["rebuildConfig"])) == cfg["rebuildSHA256"])
    spec = importlib.util.spec_from_file_location("rebuild", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    config = argparse.Namespace(**vars(args))
    config.config = Path(cfg["rebuildConfig"])
    config.action = "inspect"
    call = engine or module.docker
    try:
        return module.execute(config, call, wait=20, authorize=authorize)
    except (subprocess.CalledProcessError, ValueError):
        # A can exit between the live container snapshot and the database probes.
        # Take a fresh snapshot, but never auto-retry an interrupted promotion.
        if (args.recovery / ".writer-election").exists():
            raise
        return module.execute(config, call, wait=20, authorize=authorize)


def control(args, cfg, check_pg=topology, contact=remote, invoke=run):
    rec = parse(read(args.recovery / "isolated.json"))
    check(rec["phase"] == "isolated" and rec["manifestSHA256"] == args.manifest_sha256 and
          re.fullmatch(HEX, args.manifest_sha256) and re.fullmatch("[a-f0-9]{32}", args.attempt) and
          re.fullmatch("[a-zA-Z0-9_-]{1,128}", args.fence))
    ident = dict(attempt=args.attempt, fence=args.fence, projectId=rec["projectId"], systemId=rec["systemId"],
                 manifestSHA256=args.manifest_sha256)
    public = dict(ident)
    ident.update({k: cfg[k] for k in ("controller", "witness", "clusterId", "rebuildSHA256")})
    check(ident["controller"] != ident["witness"] and all(re.fullmatch("[a-zA-Z0-9_-]{1,128}", ident[k])
          for k in ("controller", "witness")) and re.fullmatch("[1-9][0-9]{0,19}", ident["clusterId"]))
    check(cfg["targetUnits"] and all(re.fullmatch(r"supabase-[A-Za-z0-9_@.-]+\.service", u) for u in cfg["targetUnits"]))
    unit = "supabase-region-" + digest(encode(ident))[:32] + ".service"
    def authorize(op, primary, term):
        request = dict(identity=ident, op=op, primary=primary, term=term, nonce=secrets.token_hex(16))
        reply = contact(cfg, request)
        check(all(reply.get(k) == v for k, v in request.items()) and
              re.fullmatch("[1-9][0-9]{0,19}", reply["writerEpoch"]))
        return reply["writerEpoch"]

    def verify():
        if args.action == "watch" and check_pg is topology and parse(read(cfg["rebuildConfig"])).get("autoFailover"):
            pg = reconcile(args, cfg, lambda candidate: authorize("elect", candidate, args.term))
        else:
            pg = check_pg(args, cfg)
        check(all(pg.get(k) == v for k, v in public.items()))
        if pg["phase"] == "electing":
            check(args.action == "inspect" and pg["fenced"] == ["A"] and pg["caughtUp"] is False)
            return dict(primary=None, standbys=[], writerEpoch="0", fenced=["A"])
        check(pg["phase"] == "running" and pg["caughtUp"] is True)
        primary = pg["primary"]
        if primary == "A":
            check(pg["standbys"] == ["B", "C"] and pg.get("writerEpoch", "0") == "0")
            return dict(primary="A", standbys=["B", "C"], writerEpoch="0", fenced=[])
        check(primary in ("B", "C") and pg["standbys"] == ["C" if primary == "B" else "B"]
              and pg["fenced"] == ["A"] and re.fullmatch("[1-9][0-9]{0,19}", pg["writerEpoch"]))
        return {k: pg[k] for k in ("primary", "standbys", "writerEpoch", "fenced")}
    def ask(op, layout=None):
        req = dict(identity=ident, op=op, nonce=secrets.token_hex(16))
        if layout:
            req.update(primary=layout["primary"], writerEpoch=layout["writerEpoch"])
        response = contact(cfg, req)
        check(all(response.get(k) == v for k, v in req.items()) and re.fullmatch("[1-9][0-9]{0,19}", response["term"]))
        return response["term"]
    def active():
        rows = invoke(["/usr/bin/systemctl", "list-units", "--no-legend", "--plain", "--no-pager",
                       "--state=active", unit]).splitlines()
        return any(row.split()[:1] == [unit.encode()] for row in rows)
    if args.action == "stop":
        if active():
            invoke(["/usr/bin/systemctl", "stop", unit])
        return dict(ident, phase="stopped", term=ask("stop"))
    if args.action == "watch":
        while True:
            try:
                check(parse(read(args.config, True)) == cfg)
                layout = verify()
                check(ask("renew", layout) == args.term)
            except BaseException:
                invoke(["/usr/bin/systemctl", "mask", "--now", *cfg["targetUnits"]])
                raise
            time.sleep(10)
    layout = verify()
    term = ask(args.action, layout)
    if args.action == "arm" and not active():
        invoke(["/usr/bin/systemd-run", "--collect", "--service-type=exec", "--unit=" + unit,
                "--property=ExecStopPost=/usr/bin/systemctl mask --now " + " ".join(cfg["targetUnits"]),
                "--property=UMask=0077", "--property=NoNewPrivileges=yes", sys.executable, "-I", "-B",
                str(HERE), "watch", "--config", str(args.config), "--recovery", str(args.recovery),
                "--attempt", args.attempt, "--fence", args.fence, "--manifest-sha256", args.manifest_sha256,
                "--term", term])
    check(active() and (args.action == "inspect" or ask("inspect", layout) == term))
    return dict(ident, phase="armed" if layout["primary"] else "electing", term=term, **layout)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=["arm", "inspect", "stop", "watch", "witness"])
    p.add_argument("--config", type=Path, required=True)
    p.add_argument("--recovery", type=Path)
    for arg in ("manifest-sha256", "fence", "attempt", "term"):
        p.add_argument("--" + arg)
    args = p.parse_args()
    cfg = parse(read(args.config, True))
    if args.action == "witness":
        return witness(cfg, parse(sys.stdin.buffer.read(65536)))
    check(os.geteuid() == 0 and args.recovery and (args.action != "watch" or args.term))
    return control(args, cfg)


if __name__ == "__main__":
    try:
        print(json.dumps(main(), sort_keys=True))
    except Exception as exc:
        sys.exit("Regional control refused (" + type(exc).__name__ + "). Keep target isolated.")

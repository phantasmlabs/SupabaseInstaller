#!/usr/bin/python3 -I
"""Enroll a recovered cluster and post signed observations from the site monitor."""
import argparse
from datetime import datetime, timezone
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import ssl
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit


def require(condition):
    if not condition:
        raise ValueError("invalid or stale recovery identity")


def read(path):
    path = Path(path)
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and st.st_nlink == 1 and
            st.st_uid == os.geteuid() and stat.S_ISREG(st.st_mode) and not st.st_mode & 0o077 and st.st_size < 65536)
    return path.read_bytes()


def encode(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def registration(cfg):
    site = json.loads(read(cfg["site"]))
    state = json.loads(read(Path(site["authority"]) / "authority.json"))
    require(state["config"] == hashlib.sha256(encode(site)).hexdigest() and
            state["phase"] in ("target", "electing", "quarantined"))
    req = state["monitor"]
    require(req["direction"] == "region" and state["attempt"] == req["attempt"] and
            req["plan"] == site["plan"] and req["manifest"] == state["manifest"] and req["fence"] == state["fence"]
            and re.fullmatch("[a-zA-Z0-9_-]{1,128}", req["projectId"]))
    identity = {k: req[k] for k in ("projectId", "systemId", "attempt")}
    identity.update(manifestSHA256=req["manifest"], **{k: state["control"][k] for k in ("controller", "witness", "term")})
    read(cfg["key"])
    pub = subprocess.check_output(["openssl", "pkey", "-in", cfg["key"], "-pubout", "-outform", "DER"],
                                  stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
    require(len(pub) == 44 and pub[:12].hex() == "302a300506032b6570032100")
    return dict(identity, publicKey=pub[12:].hex()), state


def sign(cfg, event):
    data, state = registration(cfg)
    data.pop("publicKey")
    require(event["attempt"] == data["attempt"] and event["manifest"] == data["manifestSHA256"]
            and event["fence"] == state["fence"] and event["projectId"] == data["projectId"]
            and event["systemId"] == data["systemId"])
    if state["phase"] == "target":
        require(event["healthy"] is True and event["route"] == "target" and event["verified"] is True
                and event["oldRegionDenied"] is True and event["caughtUp"] is True)
        primary, seats = event["primary"], event["standbys"]
        require((primary == "A" and seats == ["B", "C"]) or
                (primary in ("B", "C") and seats == [s for s in "BC" if s != primary] and event["fenced"] == ["A"]))
        status = "healthy" if primary == "A" else "degraded"
    else:
        require(event["route"] == "closed")
        status, primary, seats = "fenced", "", []
    data.update(state=status, primary=primary, standbys=seats, sequence=time.time_ns() // 1000000,
                observedAt=datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z"))
    raw = encode(data)
    with tempfile.NamedTemporaryFile() as f:
        f.write(b"SBI-HA-RECOVERY-V1\n" + raw)
        f.flush()
        sig = subprocess.check_output(["openssl", "pkeyutl", "-sign", "-rawin", "-inkey", cfg["key"], "-in", f.name],
                                      stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5)
    require(len(sig) == 64)
    return raw, sig.hex()


def send(cfg, event):
    url = urlsplit(cfg["manager"])
    require(url.scheme == "https" and url.hostname and not url.username and not url.password
            and cfg["manager"] == "https://" + url.netloc)
    body, signature = sign(cfg, event)
    data = json.loads(body)
    client = http.client.HTTPSConnection(url.hostname, url.port or 443, timeout=8,
                                         context=ssl.create_default_context(cafile=cfg.get("ca")))
    try:
        client.request("POST", "/api/ha/recoveries/" + data["projectId"] + "/report", body,
                       {"Content-Type": "application/json", "X-HA-Signature": signature})
        response = client.getresponse()
        require(response.status == 200)
        receipt = json.loads(response.read(8192))
        require(all(receipt[k] == data[k] for k in ("projectId", "attempt", "term", "sequence", "state")))
    finally:
        client.close()


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=["enrollment", "report"])
    p.add_argument("--config", type=Path, required=True)
    args = p.parse_args()
    try:
        cfg = json.loads(read(args.config))
        if args.action == "enrollment":
            print(encode(registration(cfg)[0]).decode())
        else:
            send(cfg, json.loads(sys.stdin.buffer.read(65536)))
    except Exception:
        sys.exit("Manager recovery report not confirmed. Check enrollment, TLS, and clock synchronization.")

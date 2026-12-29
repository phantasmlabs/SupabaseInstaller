"""Authenticate the ESS worker's SSH host key using an ECS-signed challenge."""
import base64
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import secrets
import socket
import subprocess
import tempfile
import time

if __name__ == "__main__":
    import sys
    sys.path.insert(0, str(Path(__file__).resolve().parent))

from ecs import require

CERT = Path(__file__).with_name("aliyun-instance-identity.pem")
CERT_HASH = "09025956e3895bfddeccdc9b37527534cdaf501bfc814be8808a12f8710a1941"
PORT = 19443


def private(address):
    ip = ipaddress.IPv4Address(address)
    require(any(ip in ipaddress.ip_network(net) for net in
                ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")), "expected private IPv4")
    return str(ip)


def userdata(anchor):
    source = Path(__file__).with_name("ess_identity_worker.py").read_text()
    # A transient unit lets cloud-init complete before the SSH installer waits on it.
    data = source.replace("@ANCHOR@", private(anchor))
    script = ("#!/bin/bash\nset -eu\numask 077\n"
              "f=$(mktemp /run/sbi-id.XXXXXXXX)\ncat > \"$f\" <<'SBI_WORKER'\n"+data+
              "SBI_WORKER\nsystemd-run --collect --unit=sbi-ess-id --property=RuntimeMaxSec=190 "
              "/usr/bin/python3 -I -B \"$f\"\n")
    return base64.b64encode(script.encode()).decode()


def verify(response, challenge, expected):
    require(len(response) <= 32768 and re.fullmatch("[0-9a-f]{32}", challenge), "invalid identity response")
    fields = json.loads(response)
    require(isinstance(fields, dict) and set(fields) == {"key", "document", "signature"}
            and all(isinstance(value, str) for value in fields.values()), "malformed identity fields")
    key = fields["key"]
    raw = base64.b64decode(key, validate=True)
    require(len(raw) == 51 and raw.startswith(b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00 "), "invalid host key")
    doc = fields["document"].encode()
    require(doc.endswith(b"}") and b'"audience"' not in doc and b"\r" not in doc and b"\n" not in doc,
            "invalid instance document")
    audience = hashlib.sha256(("sbi-ess-v1:"+challenge+":"+key).encode()).hexdigest()
    content = doc[:-1] + b',"audience":"' + audience.encode() + b'"}'
    signature = base64.b64decode("".join(fields["signature"].split()),validate=True)
    pem = CERT.read_text().strip().splitlines()
    require(hashlib.sha256(base64.b64decode("".join(pem[1:-1]))).hexdigest()==CERT_HASH, "wrong ECS certificate")
    with tempfile.NamedTemporaryFile() as f:
        f.write(content)
        f.flush()
        proc = subprocess.run(["openssl","smime","-verify","-binary","-nointern","-noverify",
                               "-inform","DER","-certfile",str(CERT),"-content",f.name],
                              input=signature,capture_output=True,timeout=5)
        require(proc.returncode == 0 and proc.stdout == content, "invalid ECS signature")
    identity = json.loads(doc)
    require(isinstance(identity, dict) and all(str(identity.get(k)) == v for k,v in expected.items()), "unexpected ECS identity")
    return "ssh-ed25519 "+key


def fetch(ident, ip, region, account):
    challenge = secrets.token_hex(16)
    address = private(ip), PORT
    deadline = time.monotonic() + 5
    while True:
        try:
            connection = socket.create_connection(address, timeout=3)
            break
        except (ConnectionRefusedError, TimeoutError) as exc:
            # cloud-init has not started the responder yet. No cloud re-query needed.
            if time.monotonic() >= deadline:
                # A new ECS can silently drop SYNs before cloud-init listens.
                # Only connection setup is retriable here, never a failed proof.
                raise ConnectionError("identity responder not listening") from exc
            time.sleep(0.25)
    with connection as conn:
        conn.sendall(challenge.encode()+b"\n")
        deadline = time.monotonic() + 6
        response = bytearray()
        while not response.endswith(b"\n"):
            remaining = deadline - time.monotonic()
            require(remaining > 0 and len(response) < 32768, "incomplete identity response")
            conn.settimeout(remaining)
            chunk = conn.recv(32768 - len(response))
            require(chunk, "missing identity response")
            response.extend(chunk)
    return verify(response,challenge,{"instance-id":ident,"private-ipv4":ip,
                                      "region-id":region,"owner-account-id":account})


def install(cloud, configuration_id):
    """One-time setup only. The runtime provider never gets a mutation method."""
    import ess

    class Setup(ess.Inventory):
        _actions = frozenset({"ModifyScalingConfiguration"})

    require(cloud.stage_public and cloud.identity_anchor and configuration_id == cloud.config,
            "expected explicit public ESS identity configuration")
    require(cloud.check_group()["TotalCapacity"] == 0, "expected empty group")
    cloud.check_inventory([])
    cfg, = cloud.rows("ScalingConfigurations", ScalingGroupId=cloud.group,
                      **{"ScalingConfigurationIds.1": cloud.config})
    if cfg.get("UserData"):
        cloud.preflight()  # Only exact matches are idempotent.
        return "already installed"
    anchor = cloud.identity_anchor
    try:
        cloud.identity_anchor = None
        cloud.preflight()
    finally:
        cloud.identity_anchor = anchor
    require(cloud.check_group()["TotalCapacity"] == 0, "group changed during setup")
    setup = Setup(cloud.cfg["profile"], cloud.cfg["region"], cloud.group, cloud.cluster, cloud.run)
    setup.api("ModifyScalingConfiguration", ScalingConfigurationId=cloud.config, UserData=userdata(anchor))
    cloud.preflight()
    return "installed and verified"


if __name__ == "__main__":
    import argparse
    parser = argparse.ArgumentParser(description="Render ESS user data locally or install it on an empty group.")
    parser.add_argument("--policy", type=Path, required=True)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--apply-to", metavar="ASC_ID", help="install on this exact scaling configuration")
    mode.add_argument("--base64", action="store_true", help="emit encoded data for ESS API")
    args = parser.parse_args()
    import compute
    policy = json.loads(args.policy.read_text(), object_pairs_hook=compute.unique)
    if args.apply_to:
        compute.validate(policy)
        print(install(compute.provider(policy, signed_identity=True), args.apply_to))
        sys.exit(0)
    encoded = userdata(policy["anchor"]["ip"])
    sys.stdout.write(encoded if args.base64 else base64.b64decode(encoded).decode())

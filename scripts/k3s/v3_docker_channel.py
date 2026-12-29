"""One-shot mutually pinned drill channel. Only loopback endpoints, no Kubernetes client."""
import base64
from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
import re
import socket
import ssl
import struct
import subprocess
import tempfile

from compute import require, unique
from v3_joint_assets import encoded, private

FORMAT = "sbi-docker-drill-v1"
MAX_HEADER = 64 << 20


def sha(data):
    return hashlib.sha256(data).hexdigest()


def digest(obj):
    return sha(encoded(obj))


def exact(sock, count):
    chunks = bytearray()
    while len(chunks) < count:
        block = sock.recv(min(count-len(chunks), 1 << 20))
        require(block, "truncated drill input")
        chunks.extend(block)
    return bytes(chunks)


def send(sock, value):
    raw = encoded(value)
    require(0 < len(raw) <= MAX_HEADER, "oversized drill message")
    sock.sendall(struct.pack("!I", len(raw)) + raw)


def receive(sock, limit=MAX_HEADER):
    size, = struct.unpack("!I", exact(sock, 4))
    require(0 < size <= limit, "invalid drill message length")
    raw = exact(sock, size)
    obj = json.loads(raw, object_pairs_hook=unique)
    require(isinstance(obj, dict) and encoded(obj) == raw, "noncanonical drill message")
    return obj


def der(cert):
    require(len(cert) <= 16384 and cert.count("BEGIN CERTIFICATE") == 1, "one certificate required")
    return ssl.PEM_cert_to_DER_cert(cert)


def openssl(args, data):
    return subprocess.run(["openssl", *args], input=data, check=True, timeout=15,
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL).stdout


def sign(key, evidence):
    result = openssl(["dgst","-sha256","-sign",str(private(key))], encoded(evidence))
    return base64.b64encode(result).decode()


def verify(cert, pin, evidence, signature):
    require(re.fullmatch("[a-f0-9]{64}", pin) and sha(der(cert)) == pin, "wrong drill signer")
    pub = openssl(["x509","-pubkey","-noout"], cert.encode())
    with tempfile.TemporaryDirectory() as tmp:
        key, sig = Path(tmp)/"peer.pub", Path(tmp)/"signature"
        key.write_bytes(pub)
        sig.write_bytes(base64.b64decode(signature, validate=True))
        openssl(["dgst","-sha256","-verify",str(key),"-signature",str(sig)], encoded(evidence))


@contextmanager
def connect(config, *, server, ready=None):
    require(set(config) == {"port","certificate","key","peer","peerSHA256"} and
            type(config["port"]) is int and 1024 <= config["port"] <= 65535, "invalid drill channel")
    cert, key, peer = (private(Path(config[k])) for k in ("certificate","key","peer"))
    pinned = peer.read_text("ascii")
    require(sha(der(pinned)) == config["peerSHA256"] and der(pinned) != der(cert.read_text("ascii")),
            "drill certificate conflict")
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER if server else ssl.PROTOCOL_TLS_CLIENT)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_3
    ctx.verify_mode = ssl.CERT_REQUIRED
    ctx.load_verify_locations(cadata=pinned)
    ctx.load_cert_chain(cert, key, password=b"")
    address = ("127.0.0.1",config["port"])
    if server:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
            listener.bind(address)
            listener.listen(1)
            if ready is not None:
                ready.set()
            listener.settimeout(180)
            stream, _ = listener.accept()
    else:
        stream = socket.create_connection(address, timeout=20)
    with stream:
        stream.settimeout(30)
        with ctx.wrap_socket(stream, server_side=server,
                             server_hostname=None if server else "sbi-drill-source") as sock:
            require(sock.getpeercert(binary_form=True) == der(pinned), "unexpected drill peer")
            sock.settimeout(600)
            yield sock, pinned

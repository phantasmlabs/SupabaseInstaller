"""Optional off-host Manager heartbeat receiver and external TLS probe.

Keep this process on an independent host behind a TLS proxy. It has no Manager
login, kubeconfig, database credentials or access to a cluster control socket.
"""
import argparse
import base64
import fcntl
import hashlib
import hmac
import http.client
import http.server
import json
import os
from pathlib import Path
import re
import secrets
import ssl
import stat
import sys
import tempfile
import time
from urllib.parse import urlsplit


def check(condition):
    if not condition:
        raise ValueError("invalid monitor binding or state")


def private(path):
    info = path.lstat()
    check(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid()
          and info.st_nlink==1 and not info.st_mode & 0o077 and info.st_size <= 65536)
    return json.loads(path.read_bytes())


def write(path, data):
    directory = path.parent.lstat()
    check(stat.S_ISDIR(directory.st_mode) and directory.st_uid == os.geteuid()
          and not directory.st_mode & 0o077 and not path.is_symlink())
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as stream:
        try:
            stream.write(json.dumps(data, sort_keys=True).encode())
            stream.flush()
            os.fsync(stream.fileno())
            os.replace(stream.name, path)
            fd = os.open(path.parent, os.O_DIRECTORY)
            try:
                os.fsync(fd)
            finally:
                os.close(fd)
        finally:
            Path(stream.name).unlink(missing_ok=True)


def sign(key, data):
    return "sha256=" + hmac.new(key.encode(), data, hashlib.sha256).hexdigest()


def send(cfg, data, event_id):
    url = urlsplit(cfg["endpoint"])
    conn = http.client.HTTPSConnection(url.hostname, url.port or 443, timeout=6,
                                       context=ssl.create_default_context())
    try:
        conn.request("POST", (url.path or "/") + ("?" + url.query if url.query else ""), data,
                     {"Content-Type": "application/json", "Idempotency-Key": event_id,
                      "X-SBI-Signature": sign(cfg["outgoingKey"], data)})
        return 200 <= conn.getresponse().status < 300
    except (OSError, http.client.HTTPException):
        return False
    finally:
        conn.close()


class Receiver:
    def __init__(self, cfg, path, now):
        url = urlsplit(cfg["endpoint"])
        check(url.scheme == "https" and url.hostname and url.username is None and not url.fragment
              and re.fullmatch("ha[.]k3s-[a-f0-9]{32}", cfg["project"])
              and all(isinstance(cfg[k], str) and 32 <= len(cfg[k]) <= 512 for k in ("incomingKey", "outgoingKey"))
              and cfg["incomingKey"] != cfg["outgoingKey"] and 130 <= cfg["timeoutSeconds"] <= 3600)
        self.cfg, self.path = cfg, path
        if not path.exists():
            write(path, dict(project=cfg["project"], start=now, last=0, down=False, pending=None))
        self.state = private(path)
        s = self.state
        check(s["project"] == cfg["project"] and type(s["down"]) is bool and
              0 < s["start"] <= now and 0 <= s["last"] <= now+5 and
              (s["pending"] is None or s["pending"]["action"] == "manager.silence"))
        self.retry = 0

    def receive(self, body, signature, event_id, now):
        check(hmac.compare_digest(sign(self.cfg["incomingKey"], body), signature))
        message = json.loads(body)
        event = message["event"]
        check(message["project"] == self.cfg["project"] and event_id == event["id"]
              and re.fullmatch("[a-f0-9]{32}", event_id))
        if event["action"] != "manager.heartbeat":
            return send(self.cfg, body, event_id)
        at = event["at"]
        check(event["outcome"] == "alive" and event["actor"] == "monitor" and
              type(at) is int and now-75 <= at <= now+5 and at >= self.state["last"])
        if at > self.state["last"]:
            self.state.update(last=at)
            write(self.path, self.state)
        return True

    def tick(self, now):
        s = self.state
        down = now - (s["last"] or s["start"]) >= self.cfg["timeoutSeconds"]
        if s["pending"] is None and down != s["down"]:
            s.update(pending=dict(id=secrets.token_hex(16), actor="watch", action="manager.silence",
                                  at=now, outcome="alert" if down else "cleared", details="heartbeat"))
            write(self.path, s)
        msg = s["pending"]
        if msg is not None and now >= self.retry:
            data = json.dumps(dict(project=s["project"], event=msg), separators=(",", ":")).encode()
            if send(self.cfg, data, msg["id"]):
                s.update(down=msg["outcome"] == "alert", pending=None)
                write(self.path, s)
            else:
                self.retry = now+30


def serve(cfg, path):
    check(path.is_absolute() and 1024 <= cfg["port"] <= 65535)
    lock = os.open(path.with_suffix(".lock"), os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    receiver = Receiver(cfg, path, int(time.time()))

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            self.connection.settimeout(5)
            try:
                size = int(self.headers["Content-Length"])
                check(self.path == "/manager-events" and not self.headers.get("Transfer-Encoding")
                      and len(self.headers.get_all("Content-Length")) == 1 and 0 < size <= 16384)
                data = self.rfile.read(size)
                check(len(data) == size)
                ok = receiver.receive(data, self.headers["X-SBI-Signature"],
                                      self.headers["Idempotency-Key"], int(time.time()))
            except (ValueError, TypeError, KeyError, RecursionError, AttributeError):
                self.send_error(403)
                return
            self.send_response(204 if ok else 503)
            self.end_headers()

    class Server(http.server.HTTPServer):
        def get_request(self):
            sock,addr=super().get_request()
            sock.settimeout(5)
            return sock,addr

    with Server(("127.0.0.1", cfg["port"]), Handler) as server:
        server.timeout = 2
        while True:
            receiver.tick(int(time.time()))
            server.handle_request()


def destination(cfg):
    host = cfg["host"]
    binding = cfg["identity"]
    check(set(binding) == {"cluster","namespace","namespaceUID","name","operation","keysUID"}
          and all(isinstance(v,str) and 0<len(v)<=253 for v in binding.values())
          and re.fullmatch("[a-f0-9]{32}", binding["operation"]) and len(host)<=253
          and "." in host and all(re.fullmatch("[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?", l)
                                  for l in host.split(".")))
    return host,binding


def probe(cfg, now):
    # Never fetch a URL from incoming webhook data or a Kubernetes resource.
    host,binding=destination(cfg)
    public=cfg["publicKey"]
    check(isinstance(public,str) and len(public)<=4096)
    if not re.fullmatch(r"sb_publishable_[A-Za-z0-9_-]{12,}",public):
        # Reject accidental use of service or user credentials. The gateway
        # validates the actual project key over the usual authenticated path.
        check(re.fullmatch(r"[A-Za-z0-9_-]+[.][A-Za-z0-9_-]+[.][A-Za-z0-9_-]+",public))
        claims=public.split(".")[1]
        jwt=json.loads(base64.urlsafe_b64decode(claims+"="*(-len(claims)%4)))
        check(isinstance(jwt,dict) and jwt.get("role")=="anon" and "sub" not in jwt)
    receipt = dict(identity=binding, host=host, at=now, ok=False)
    conn = http.client.HTTPSConnection(host, 443, timeout=6, context=ssl.create_default_context())
    try:
        conn.connect()
        receipt["certificateExpires"] = int(ssl.cert_time_to_seconds(conn.sock.getpeercert()["notAfter"]))
        conn.request("GET","/auth/v1/health",headers={"Accept":"application/json","apikey":public})
        response = conn.getresponse()
        data = response.read(8193)
        if response.status == 200 and len(data)<=8192:
            info = json.loads(data)
            receipt["ok"] = isinstance(info,dict) and isinstance(info.get("version"),str) and bool(info["version"])
    except (OSError, ValueError, http.client.HTTPException):
        pass
    finally:
        conn.close()
    return receipt


def envelope(cfg, receipt):
    key=cfg["probeKey"]
    check(isinstance(key,str) and 32<=len(key)<=512 and
          key not in (cfg.get("incomingKey"),cfg.get("outgoingKey"),cfg.get("publicKey")))
    data=json.dumps(receipt,sort_keys=True,separators=(",",":"),allow_nan=False).encode()
    return sign(key,b"sbi-external-probe-v1\n"+data).encode()+b"\n"+data+b"\n"


def accept(cfg, message, directory, now):
    # The trust file, not the incoming message, selects the destination.
    # Never let the sender choose an output path or supply a kubeconfig.
    host,binding=destination(cfg)
    check(len(message)<=8192)
    _,data,tail=message.split(b"\n")
    receipt=json.loads(data)
    check(not tail and hmac.compare_digest(envelope(cfg,receipt),message))
    stamp=receipt["at"]
    expiry=receipt.get("certificateExpires")
    check(type(stamp) is int and now-60<=stamp<=now+2 and type(receipt["ok"]) is bool and
          set(receipt) in ({"identity","host","at","ok"},{"identity","host","at","ok","certificateExpires"}) and
          receipt["identity"]==binding and receipt["host"]==host and
          (("certificateExpires" not in receipt and not receipt["ok"]) or
           type(expiry) is int and stamp<expiry<=stamp+3650*86400))
    path=directory/("probe-"+binding["operation"]+".json")
    lock=os.open(path.with_suffix(".lock"),os.O_CREAT|os.O_RDWR|os.O_NOFOLLOW,0o600)
    try:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        if path.exists():
            previous=private(path)
            check(previous["identity"]==binding and previous["host"]==host and
                  type(previous["at"]) is int and previous["at"]<stamp)
        write(path,receipt)
    finally:
        os.close(lock)


if __name__=="__main__":
    sys.path.insert(0,str(Path(__file__).resolve().parent))
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action",choices=("serve","probe","emit","accept","accept-project"))
    parser.add_argument("config",type=Path)
    parser.add_argument("state",type=Path,nargs="?")
    args=parser.parse_args()
    os.umask(0o077)
    try:
        settings=private(args.config)
        check((args.action in ("serve","probe"))==(args.state is not None))
        if args.action=="probe":
            write(args.state,probe(settings,int(time.time())))
        elif args.action=="emit":
            sys.stdout.buffer.write(envelope(settings,probe(settings,int(time.time()))))
        elif args.action in ("accept","accept-project"):
            import cluster_join
            check(os.geteuid()==0)
            directory=cluster_join.STARTER_STATE
            if args.action=="accept-project":
                import public_entry
                directory=public_entry.receiver(settings)
            accept(settings,sys.stdin.buffer.read(8193),directory,int(time.time()))
        else:
            serve(settings,args.state)
    except (ValueError, KeyError, TypeError, OSError, RecursionError, AttributeError):
        raise SystemExit("Manager watch configuration, state or listener unavailable") from None

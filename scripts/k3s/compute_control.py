"""Optional local Manager bridge. Only a fixed pool and operator-defined limits are exposed."""
from contextlib import contextmanager
import json
import os
import socketserver
import stat
import threading
import time

import checkpoint


def limits(cfg, maximum, monthly):
    if not (type(maximum) is int and cfg["minNodes"] <= maximum <= cfg["maxNodes"]
            and type(monthly) is int and 0 <= monthly <= cfg.get("maxMonthlyCents", 0)):
        raise ValueError("outside operator limits")
    return dict(maxNodes=maximum, maxMonthlyCents=monthly)


def view(pool, cfg):
    data = pool.data
    cloud = pool.cfg.get("ecs", {})
    profiles = []
    if cfg.get("ecsTemplates"):
        for label, spec in {"default": cfg["ecs"], **cfg["ecsTemplates"]}.items():
            profiles.append(dict(label=label, **{k: spec[k] for k in ("region", "zone", "instanceType",
                "vSwitchId", "securityGroupId", "imageId", "systemDiskGiB", "maxHourlyCents")}))
    return dict(templates=profiles, template=data.get("template", "default"), currency=cloud.get("currency", "CNY"),
                region=cloud.get("region", ""), instanceType=cloud.get("instanceType", ""),
                nextReservation=744*cloud.get("maxHourlyCents", 0), signal=data["history"].get("signal", "hold"),
                application=pool.app, namespace=pool.ns, revision=data.get("revision", 0),
                operation=data["operation"], paused=data.get("paused", False),
                minNodes=cfg["minNodes"], ceiling=cfg["maxNodes"], maxNodes=pool.cfg["maxNodes"],
                monthlyCeiling=cfg.get("maxMonthlyCents", 0), monthly=pool.cfg.get("maxMonthlyCents", 0),
                reserved=data["reserved"], month=data["month"], workers=len(data["workers"]),
                purchases="ecs" in cfg and data.get("purchases", True),
                pending=(data["pending"] or {}).get("action", ""), cloud="ecs" in cfg,
                events=[dict(at=int(e["at"]), action=e["action"]) for e in data["events"][-8:]])


def apply(pool, cfg, request):
    action = request["action"]
    if action == "status":
        return view(pool, cfg)
    data = pool.data
    if (request["operation"] != data["operation"] or type(request["revision"]) is not int
            or request["revision"] != data.get("revision", 0)):
        raise ValueError("stale request")
    if action in ("pause", "resume"):
        pool.pause(action == "pause", time.time())
    elif action == "template":
        label = request["template"]
        if (not data.get("paused") or data["workers"] or data["pending"] or not cfg.get("ecsTemplates")
                or not data.get("purchases", True) or label not in {"default", *cfg["ecsTemplates"]}):
            raise ValueError("pause with no managed workers or pending changes before switching")
        spec = cfg["ecs"] if label == "default" else cfg["ecsTemplates"][label]
        pool.select_template(spec)
        data.update(template=label, revision=data.get("revision", 0)+1)
        pool.event("template-"+label, {"name":pool.app}, time.time())
    elif action == "revoke" and "ecs" in cfg:
        data["purchases"] = False
        data["revision"] = data.get("revision", 0) + 1
        pool.event("purchases-revoked", {"name":pool.app}, time.time())
    elif action == "limits" and not data["pending"]:
        new = limits(cfg, request["maxNodes"], request["monthly"])
        data["limits"] = new
        pool.cfg = dict(pool.cfg, **new)
        data["history"].update(signal="hold", windows=0)
        data["revision"] = data.get("revision", 0) + 1
        pool.event("limits-updated", {"name":pool.app}, time.time())
    else:
        raise ValueError("unknown action or pending operation")
    return view(pool, cfg)


@contextmanager
def serve(path, state, factory, cfg):
    if path is None:
        yield
        return
    parent = path.parent.lstat()
    if not (path.is_absolute() and stat.S_ISDIR(parent.st_mode) and parent.st_uid == os.geteuid()
            and not parent.st_mode & 0o022):
        raise ValueError("use a protected local socket directory")
    # Only remove an abandoned socket inside the protected directory.
    if path.exists():
        import socket
        if not stat.S_ISSOCK(path.lstat().st_mode):
            raise ValueError("unexpected control socket path")
        with socket.socket(socket.AF_UNIX) as probe:
            probe.settimeout(1)
            try:
                probe.connect(str(path))
            except ConnectionRefusedError:
                path.unlink()
            else:
                raise ValueError("controller already listening")
    class Handler(socketserver.StreamRequestHandler):
        def handle(self):
            self.connection.settimeout(3)
            try:
                raw = self.rfile.readline(2049)
                if len(raw) > 2048 or not raw.endswith(b"\n"):
                    raise ValueError("invalid command")
                req = json.loads(raw)
                if req["action"] == "status":
                    class Snapshot:
                        def read(self):
                            record = checkpoint.snapshot(state)
                            if not record:
                                raise ValueError("not ready")
                            return record
                    out = view(factory(Snapshot()), cfg)
                else:
                    with checkpoint.locked(state) as journal:
                        if not journal.read():
                            raise ValueError("not ready")
                        out = apply(factory(journal), cfg, req)
            except (ValueError, TypeError, KeyError, OSError):
                out = {"blocked": True}
            self.wfile.write(json.dumps(out).encode()+b"\n")
    with socketserver.UnixStreamServer(str(path), Handler) as server:
        try:
            os.chown(path, 10001, -1)
            os.chmod(path, 0o600)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                yield
            finally:
                server.shutdown()
                thread.join()
        finally:
            path.unlink(missing_ok=True)

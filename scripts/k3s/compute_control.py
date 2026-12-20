"""Optional local Manager bridge. Only a fixed pool and operator-defined limits are exposed."""
from contextlib import contextmanager
import json
import os
import secrets
import socketserver
import stat
import threading
import time

import checkpoint
import ess_budget
import project_ess_cloud as provision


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


def deployment_windows(policy):
    result = {}
    for key, low, high in (("upWindows", 1, 60), ("downWindows", 1, 120), ("cooldown", 0, 3600)):
        value = policy[key]
        if type(value) is not int or not low <= value <= high:
            raise ValueError("invalid scaling window")
        result[key] = value
    return result


class InsufficientBudget(ValueError):
    pass


def effective_reservation(data, spec, now):
    return ess_budget.current(data, spec["maxHourlyCents"], now)[0]


class GroupBusy(ValueError):
    pass


class CloudChange(ValueError):
    pass


class ESSControl:
    """Dedicated project socket. Approval is short-lived and never survives a restart."""

    def __init__(self):
        self.plan = None
        self.catalog = None

    def options(self, cfg, now):
        spec = cfg["ecs"]
        key = spec["instanceType"], spec["maxHourlyCents"]
        if not self.catalog or self.catalog[0] != key or now >= self.catalog[1]:
            rows = provision.templates(cfg)
            self.catalog = (key, now + 120, rows)
        return [dict(row, nextReservation=ess_budget.next_reservation(row["hourlyCents"], now))
                for row in self.catalog[2]]

    @staticmethod
    def validate(pool, cfg, policy, now):
        data = pool.data
        if set(policy) != {"enabled", "maxWorkers", "budgetCents", "upWindows", "downWindows", "cooldown", "template"}:
            raise ValueError("invalid ESS policy")
        # ESS is pinned to a specific scaling configuration. Never fall back to RunInstances.
        if (type(policy["enabled"]) is not bool or not isinstance(policy["template"], str)
                or type(policy["maxWorkers"]) is not int or policy["maxWorkers"] < 1
                or data["pending"] or data.get("shrinking")
                or (data.get("coreBuild") and not data["coreBuild"].get("complete"))):
            raise ValueError("controller busy or incompatible policy")
        bounds = limits(cfg, cfg["minNodes"] + policy["maxWorkers"], policy["budgetCents"])
        if policy["enabled"]:
            if not data.get("purchases", True):
                raise ValueError("purchases revoked")
            reservation = ess_budget.next_reservation(cfg["ecs"]["maxHourlyCents"], now)
            required = reservation
            if data.get("paused") and len(data["workers"]) < policy["maxWorkers"]:
                required += effective_reservation(data, cfg["ecs"], now)
            if policy["budgetCents"] < required:
                raise InsufficientBudget("budget")
        return bounds, deployment_windows(policy)

    def handle(self, pool, cfg, req):
        binding = dict(cluster=cfg["cluster"], namespace=pool.ns, application=pool.app)
        if ("ess" not in cfg or "ecsTemplates" in cfg
                or any(req[k] != v for k, v in binding.items())):
            raise ValueError("ESS project mismatch")
        data = pool.data
        cfg = dict(cfg, **data.get("essBinding", {}))
        active = data.get("essTemplate", "default")
        options = self.options(cfg, time.time())
        for row in options:
            if row["label"] == "default":
                row["label"] = active
        proof = dict(binding, operation=data["operation"], identity=data["identity"],
                     revision=data.get("revision", 0), workers=data["workers"],
                     month=data["month"], reserved=data["reserved"])
        payload = {k:v for k,v in req.items() if k not in binding and k != "action"}
        preview = None
        now = time.time()
        reserved, estimated = ess_budget.current(data, cfg["ecs"]["maxHourlyCents"], now)
        if req["action"] == "essPlan":
            self.plan = None
            selected = next((row for row in options if row["label"] == payload.get("template")), None)
            if not selected:
                raise ValueError("unknown worker template")
            cloud_plan = None
            if not cfg["ess"] or payload["template"] != active:
                if payload.get("enabled") is not False or not data.get("paused") or data["workers"] or data["pending"]:
                    raise GroupBusy()
                try:
                    cloud_plan = provision.preview(cfg, "default" if payload["template"] == active else payload["template"])
                    if (cloud_plan["ecs"]["maxHourlyCents"] != selected["hourlyCents"]
                            or cloud_plan["ecs"]["instanceType"] != selected["instanceType"]):
                        self.catalog = None
                        raise ValueError("changed price")
                except (ValueError, OSError, KeyError) as exc:
                    raise CloudChange() from exc
            self.validate(pool, dict(cfg, ecs=cloud_plan["ecs"]) if cloud_plan else cfg, payload, now)
            preview = dict(payload, approval=secrets.token_hex(32), expires=int(now)+300)
            self.plan = (proof, preview, cloud_plan)
        elif req["action"] == "essApply":
            if self.plan is None or set(payload) != {"approval"}:
                raise ValueError("missing ESS plan")
            expected, plan, cloud_plan = self.plan
            if (proof != expected or now >= plan["expires"] or not isinstance(payload["approval"], str)
                    or not secrets.compare_digest(payload["approval"], plan["approval"])):
                raise ValueError("expired or stale ESS plan")
            self.plan = None
            policy = {k:v for k,v in plan.items() if k not in ("approval", "expires")}
            proposed = dict(cfg, ecs=cloud_plan["ecs"]) if cloud_plan else cfg
            bounds, windows = self.validate(pool, proposed, policy, now)

            def commit(resource):
                if not resource["ess"]:
                    raise ValueError("missing ESS binding")
                if cloud_plan:
                    data.update(essBinding=resource, essTemplate=policy["template"])
                data.update(limits=bounds, scalingWindows=windows, paused=not policy["enabled"],
                            revision=proof["revision"]+1)
                data["history"].update(signal="hold", windows=0)
                pool.cfg = dict(cfg, **resource, **bounds, **windows)
                pool.event("ess-deployed" if policy["enabled"] else "ess-paused", {"name":pool.app}, now)

            if cloud_plan:
                if not data.get("paused") or data["workers"]:
                    raise GroupBusy()
                try:
                    provision.deploy(cfg, cloud_plan, commit)
                except (OSError, ValueError, KeyError) as exc:
                    raise CloudChange() from exc
                active = policy["template"]
                cfg = dict(cfg, **data["essBinding"])
                self.catalog = None
            else:
                commit(dict(ecs=cfg["ecs"], ess=cfg["ess"]))
        elif req["action"] != "essStatus" or payload:
            raise ValueError("unsupported ESS operation")
        live = pool.cfg
        spec = cfg["ecs"]
        policy = dict(enabled=not data.get("paused", False), template=active,
                      maxWorkers=live["maxNodes"]-cfg["minNodes"], budgetCents=live["maxMonthlyCents"],
                      upWindows=live.get("upWindows", 3), downWindows=live.get("downWindows", 12),
                      cooldown=live.get("cooldown", 300))
        result = dict(policy=policy, region=spec["region"], workers=len(data["workers"]),
                      ceiling=cfg["maxNodes"]-cfg["minNodes"], monthlyCeiling=cfg["maxMonthlyCents"],
                      reserved=reserved, estimatedCents=estimated, nextReservation=ess_budget.next_reservation(spec["maxHourlyCents"], now),
                      pending=(data["pending"] or {}).get("action", ""),
                      templates=options, configured=bool(cfg["ess"]))
        if preview:
            result["preview"] = preview
        return {"ess": result}


@contextmanager
def serve(path, state, factory, cfg, *, ess_only=False, uid=10001):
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
    controller = ESSControl() if ess_only else None
    class Handler(socketserver.StreamRequestHandler):
        def handle(self):
            self.connection.settimeout(3)
            try:
                raw = self.rfile.readline(2049)
                if len(raw) > 2048 or not raw.endswith(b"\n"):
                    raise ValueError("invalid command")
                req = json.loads(raw)
                if req["action"] == ("essStatus" if controller else "status"):
                    class Snapshot:
                        def read(self):
                            record = checkpoint.snapshot(state)
                            if not record:
                                raise ValueError("not ready")
                            return record
                    pool = factory(Snapshot())
                    out = controller.handle(pool, cfg, req) if controller else view(pool, cfg)
                else:
                    with checkpoint.locked(state) as journal:
                        if not journal.read():
                            raise ValueError("not ready")
                        pool = factory(journal)
                        out = controller.handle(pool, cfg, req) if controller else apply(pool, cfg, req)
            except GroupBusy:
                out = {"blocked": True, "reason": "busy"}
            except CloudChange:
                out = {"blocked": True, "reason": "cloud"}
            except InsufficientBudget:
                out = {"blocked": True, "reason": "budget"}
            except (ValueError, TypeError, KeyError, OSError):
                out = {"blocked": True}
            self.wfile.write(json.dumps(out).encode()+b"\n")
    with socketserver.UnixStreamServer(str(path), Handler) as server:
        try:
            os.chown(path, uid, -1)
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

"""Read V3 runtime state and reconcile one bound Deployment per revision."""
import base64
import hashlib
import ipaddress
import os
import tempfile
import importlib.util
import json
from pathlib import Path
import re
import secrets
from urllib.parse import urlsplit

from project_worker import require
import v3_worker_limits as workers

# Reuse the panel's allowlists. The standalone worker distribution copies the
# same module next to this file under the unambiguous name v3_fields.py.
source = Path(__file__).with_name("v3_fields.py")
if not source.exists():
    source = Path(__file__).resolve().parents[2] / "deploy/local-workers/settings.py"
spec = importlib.util.spec_from_file_location("v3_fields", source)
fields = importlib.util.module_from_spec(spec)
fields.require, fields.json, fields.re = require, json, re
spec.loader.exec_module(fields)

OWNER = "supabase-manager.io/elastic-install"
REV = "supabase-manager.io/runtime-revision"
CHANNELS = "supabase-manager.io/runtime-channels"
PREFIX = "SBI_FN_"
AUTH = dict(fields.AUTH_FIELDS, signup=("DISABLE_SIGNUP", False), site=("SITE_URL", ""),
            redirect=("URI_ALLOW_LIST", ""), emailConfirm=("MAILER_AUTOCONFIRM", True),
            totp=("MFA_TOTP_ENROLL_ENABLED", True), emailRate=("RATE_LIMIT_EMAIL_SENT", 2))
AUTH["email.passwordRequirements"] = ("PASSWORD_REQUIRED_CHARACTERS", "")
RT = {key: field for key, field in fields.EXTRA_FIELDS.items() if field[0] == "rt"}
ROLES = ("auth", "storage", "functions", "realtime")
SERVICE_ROLES = (*ROLES, "rest", "studio")
RETAINED_ID = "••••••••"
INVERT = {"signup", "emailConfirm"}


def channel(key):
    return key in ("smtp", "phone", "captcha") or key.startswith("oauth.") and key[6:] in fields.OAUTH


def validate(obj, cfg, name):
    m = obj["metadata"]
    require(m["namespace"] == cfg["namespace"] and m["name"] == name and m.get("uid")
            and not m.get("deletionTimestamp") and m["annotations"][OWNER] == cfg["project"][7:])
    return m


def read(p):
    cfg = p.cfg
    require(cfg.get("v3View") and cfg.get("independentApps") and p.id == cfg["project"]
            and p.id.startswith("ha.k3s-") and p.get("namespace/kube-system")["metadata"]["uid"] == cfg["cluster"])
    deployments, envs = {}, {}
    rev, applied = 1, True
    roles = [r for r in SERVICE_ROLES if r in ROLES or r in cfg.get("serviceRoles", [])]
    for role in roles:
        ref = cfg["application"] + "-" + role
        dep = deployments[role] = p.get("deployment/" + ref)
        m = validate(dep, cfg, ref)
        if role == "functions":
            require(m["uid"] == cfg["uid"])
        rev = max(rev, int(m["annotations"].get(REV, "1")))
        spec, status = dep["spec"], dep.get("status", {})
        count = spec.get("replicas", 1)
        paused = m["annotations"].get(PAUSED) == m["uid"] and count == 0
        applied &= status.get("observedGeneration", 0) >= m["generation"] and (count > 0 or paused) and all(
            status.get(k, 0) == count for k in ("updatedReplicas", "availableReplicas", "replicas"))
        if role == "studio":
            require(sorted(c["name"] for c in spec["template"]["spec"]["containers"]) == ["meta", "studio"])
            continue
        c, = spec["template"]["spec"]["containers"]
        require(c["name"] == role)
        envs[role] = {v["name"]: v for v in c.get("env", [])}
        require(len(envs[role]) == len(c.get("env", [])))
    ref = cfg["application"]+"-pg"
    deployments["pg"] = p.get("deployment/"+ref)
    validate(deployments["pg"],cfg,ref)
    return deployments, envs, rev, applied and workers.applied(p,deployments["functions"])


def invert(v):
    require(v in ("true", "false"))
    return "false" if v == "true" else "true"


def mail_fields(key):
    require(key.startswith("mailer.") and key[7:] in fields.MAIL)
    suffix = re.sub(r"([A-Z])", r"_\1", key.split(".")[2]).upper()
    flag = None
    if key.startswith("mailer.notifications."):
        flag = "GOTRUE_MAILER_NOTIFICATIONS_" + suffix + "_ENABLED"
        suffix += "_NOTIFICATION"
    return "GOTRUE_MAILER_SUBJECTS_" + suffix, "GOTRUE_MAILER_TEMPLATES_" + suffix, flag


def mail_path(cfg, name):
    # No arbitrary file paths or remote fetches from API inputs.
    origin = cfg["mailOrigin"]
    parsed = urlsplit(origin)
    require(parsed.scheme == "http" and parsed.port and origin == f"http://{parsed.hostname}:{parsed.port}")
    addr = ipaddress.IPv4Address(parsed.hostname)
    require(any(addr in ipaddress.ip_network(n) for n in ("10.0.0.0/8","172.16.0.0/12","192.168.0.0/16")))
    root = Path(cfg["mailRoot"])
    require(root.is_absolute() and root.resolve() == root and root.is_dir() and not root.stat().st_mode & 0o022)
    require(re.fullmatch(r"[a-f0-9]{64}\.html", name))
    path = root / name
    require(not path.is_symlink())
    return path


def read_mail(cfg, auth, values):
    if not cfg.get("mailOrigin"):
        return
    origin = cfg["mailOrigin"] + "/"
    for suffix in fields.MAIL:
        key = "mailer." + suffix
        subject, url, flag = mail_fields(key)
        link = auth.get(url, {}).get("value", "")
        if not link.startswith(origin):
            continue
        name = link[len(origin):]
        path = mail_path(cfg, name)
        require(path.is_file() and path.stat().st_size <= 32768)
        body = path.read_bytes()
        require(hashlib.sha256(body).hexdigest() + ".html" == name)
        data = {"subject":auth[subject]["value"], "body":body.decode()}
        if flag:
            data = {"enabled":auth[flag]["value"] == "true", "template":data}
        values[key] = json.dumps(data, ensure_ascii=False, separators=(",",":"))


def publish_mail(files):
    for path, content in files.items():
        if path.exists():
            require(path.is_file() and path.read_bytes() == content)
            continue
        with tempfile.NamedTemporaryFile(dir=path.parent) as tmp:
            tmp.write(content)
            tmp.flush()
            os.fchmod(tmp.fileno(), 0o640)
            os.fsync(tmp.fileno())
            os.link(tmp.name, path)


def database(cfg, dep):
    containers = {c["name"]:c for c in dep["spec"]["template"]["spec"]["containers"]}
    pg = containers["postgres"]
    pool = containers.get("pgbouncer")
    result = {}
    # Explicit flags win over defaults baked into images. Do not query a
    # privileged DB account or read the Secret that holds pool credentials.
    args = " ".join(pg.get("command", []) + pg.get("args", []))
    for option, key in (("shared_buffers","sharedBuffers"), ("max_connections","maxConnections")):
        matches = re.findall(r"(?:^|\s)-c\s+"+option+r"=([0-9]+(?:kB|MB|GB)?)(?:\s|$)", args)
        if matches:
            result["database."+key] = matches[-1]
    if pool:
        port, = [entry["containerPort"] for entry in pool["ports"] if entry["name"]=="pool"]
        result["network.poolerPort"] = result["pooler.transactionPort"] = str(port)
        result["pooler.sessionPort"] = str(port)
        result["pooler.kind"] = "pgbouncer"
    for name, value in cfg.get("runtimeDatabase", {}).items():
        require(str(value).isascii() and re.fullmatch(r"[1-9][0-9]*(?:kB|MB|GB)?" if name=="sharedBuffers"
                                                      else r"[1-9][0-9]*", str(value)))
        if name in ("maxConnections", "sharedBuffers"):
            result["database."+name] = str(value)
        elif pool and name in ("poolSize", "maxClientConnections", "internalDbPoolSize"):
            result["pooler."+name] = str(value)
    return result


def snapshot(cfg, deps, envs):
    api = cfg["api"].rstrip("/")
    origin = urlsplit(api)
    require(origin.scheme == "https" and origin.hostname and not origin.path and not origin.query
            and not origin.fragment and origin.username is None and origin.port != 0)
    values = {"publicBase": api, "apiOrigin": api, "network.gateway": cfg.get("gateway", "nginx"),
              "network.apiPort": str(urlsplit(api).port or 443), "network.directDatabasePort": "0"}
    values.update(database(cfg, deps["pg"]))
    read_mail(cfg, envs["auth"], values)
    enabled = {"gateway", "rest", "database", *ROLES}
    for name in enabled | {"supavisor", "studio", "postgresMeta", "logs", "vector", "directDb", "imgproxy"}:
        values["services."+name] = str(name in enabled or name in cfg.get("runtimeServices", [])).lower()
    for role in SERVICE_ROLES:
        if role in deps:
            values["services."+role] = str(deps[role]["spec"].get("replicas", 1) > 0).lower()
    if "studio" in deps:
        values["services.postgresMeta"] = values["services.studio"]
    for key, (suffix, default, *_) in AUTH.items():
        item = envs["auth"].get("GOTRUE_"+suffix, {})
        value = item.get("value", str(default).lower())
        if key in INVERT and "value" in item:
            value = invert(value)
        values[key] = value
    values["site"] = values["site"] or api
    for key, (_, name, default, _) in RT.items():
        values[key] = envs["realtime"].get(name, {}).get("value", str(default))
    store = envs["storage"]
    values["fileLimit"] = str(int(store["FILE_SIZE_LIMIT"]["value"]) // 1048576)
    if store.get("STORAGE_BACKEND", {}).get("value") == "s3":
        # Access credentials, endpoints with signed parameters and bucket IDs are not inferred from Secrets.
        # The original form requires a non-empty identifier even for an unchanged
        # key pair. Only attest to the two project Secret references, never return
        # the identifier or use this display marker as an actual credential.
        retained = all(
            store.get(key, {}).get("valueFrom", {}).get("secretKeyRef", {}) ==
            {"name":cfg["application"]+"-s3", "key":key}
            for key in ("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"))
        storage = dict(backend="s3", secretAccessKeySet=retained,
                       accessKeyId=RETAINED_ID if retained else "",
                       secretAccessKey=dict(action=""),
                       forcePathStyle=store.get("GLOBAL_S3_FORCE_PATH_STYLE", {}).get("value") == "true",
                       s3CompatibleApi=store.get("S3_PROTOCOL_ENABLED", {}).get("value") == "true")
        public = cfg.get("runtimeStorage", {})
        for name, pattern in (("bucket", r"[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]"),
                              ("region", r"[A-Za-z0-9-]{1,61}"),
                              ("endpoint", r"https://[A-Za-z0-9.-]+(:[0-9]+)?")):
            if name in public:
                require(re.fullmatch(pattern, public[name]))
                storage[name] = public[name]
        values["storage"] = json.dumps(storage)
    elif store.get("STORAGE_BACKEND", {}).get("value") == "file":
        values["storage"] = json.dumps(dict(backend="local",
            s3CompatibleApi=store.get("S3_PROTOCOL_ENABLED", {}).get("value") == "true",
            forcePathStyle=False, secretAccessKeySet=False))
    overrides = json.loads(deps["functions"]["metadata"]["annotations"].get(workers.MARK,"{}"))
    workers.limits(overrides)
    values.update(overrides)
    values["workerLimitsEnabled"] = str(bool(cfg.get("workerBudget") and cfg.get("functionWrite") is True
        and cfg.get("runtimeWrite") is True and "functions" in cfg.get("runtimeRoles",ROLES))).lower()
    values["verifyJWT"] = envs["functions"].get("HA_VERIFY_JWT", {}).get("value", "true")
    annotations = deps["auth"]["metadata"]["annotations"]
    channels = json.loads(annotations.get(CHANNELS, "{}"))
    for key, raw in channels.items():
        require(channel(key))
        data = json.loads(raw)
        secret = "password" if key == "smtp" else "secret"
        require(data[secret] == {"action": ""})
        state = {"values": {}, "private": {key:"present"} if data[secret+"Set"] else {}}
        fields.channel_config(state, key, raw)
        values[key] = state["values"][key]
    names = {}
    for name, item in envs["functions"].items():
        if name.startswith(PREFIX):
            var = name[len(PREFIX):]
            require(re.fullmatch("[A-Z][A-Z0-9_]{0,62}", var))
            ref = item["valueFrom"]["secretKeyRef"]
            require(ref["name"] == cfg["application"]+"-runtime")
            names[var] = ref["key"]
    return dict(values=values, secrets=names)


def secret_ref(name, secret, key):
    return dict(name=name, valueFrom=dict(secretKeyRef=dict(name=secret, key=key)))


def patch(p, ref, obj, edits):
    m = obj["metadata"]
    ops = [dict(op="test", path="/metadata/"+k, value=m[k]) for k in ("uid","resourceVersion")]
    # Secrets must never appear in argv, command failures or a last-applied annotation.
    p.call("patch", ref, "--type=json", "--patch-file=/dev/stdin",
           body=json.dumps(ops+edits).encode(), timeout=10)


PAUSED = "supabase-manager.io/runtime-paused"
SCALE_JOB = "supabase-manager.io/runtime-scale-job"


def service_changes(p, deps, values, edits, rev):
    """Roll out a verified settings form. No generic scale or pod mutation API."""
    changes = {}
    for key, value in edits.items():
        require(key.startswith("services.") and key in values and value in ("true", "false"))
        if values[key] == value:
            continue
        role = key[9:]
        # Studio and Meta share one pod. Either off switch stops the unit.
        if role == "postgresMeta":
            require(value == "false" or edits.get("services.studio") == "true")
            role = "studio"
        if role not in SERVICE_ROLES or role not in p.cfg.get("serviceRoles", []):
            raise ManagedSetting("services")
        require(role in deps)
        require(role not in changes or changes[role] == value)
        changes[role] = value
    require(changes)
    def enabled(role):
        return changes.get(role, values["services."+role]) == "true"
    require(not enabled("storage") or enabled("rest"))
    require(not enabled("imgproxy") or enabled("storage"))
    token = secrets.token_hex(16)
    planned = []
    # Stop dependants first, resume prerequisites first. Compensation reverses
    # this order also when the API timed out after persisting a patch.
    def order(role):
        if role == "rest":
            return -1 if enabled(role) else 1
        return 0
    for role in sorted(changes, key=order):
        value = changes[role]
        dep = deps[role]
        before = dep["spec"].get("replicas", 1)
        desired = int(value == "true")
        meta = dep["metadata"]
        annotations = dict(meta["annotations"])
        require(before == 1-desired and "supabase-manager.io/autoscale" not in annotations
                and not dep["spec"].get("paused") and not meta.get("ownerReferences"))
        # Never revive a workload scaled down by a different controller.
        if desired:
            require(annotations.pop(PAUSED, None) == meta["uid"])
        else:
            require(PAUSED not in annotations)
            annotations[PAUSED] = meta["uid"]
        annotations.update({REV: str(rev+1), SCALE_JOB:token})
        planned.append(("deployment/"+meta["name"], dep, desired, annotations))

    def scale(ref, dep, count, annotations):
        patch(p, ref, dep, [dict(op="replace",path="/metadata/annotations",value=annotations),
                            dict(op="add",path="/spec/replicas",value=count)])

    submitted = []
    try:
        for change in planned:
            submitted.append(change)
            scale(*change)
    except Exception:
        # A timeout may mean the API committed the request. Only compensate our
        # own exact changes. Keep the advanced revision to invalidate stale UI.
        for ref, old, desired, annotations in reversed(submitted):
            try:
                live = p.get(ref)
                m = validate(live, p.cfg, old["metadata"]["name"])
                if (m["uid"] == old["metadata"]["uid"] and m["annotations"] == annotations
                        and live["spec"] == dict(old["spec"],replicas=desired)):
                    prior = dict(old["metadata"]["annotations"], **{REV:str(rev+1)})
                    scale(ref, live, 1-desired, prior)
            except Exception:
                # An uncertain write must not be blindly retried or reported as applied.
                continue
        raise ValueError("service change not confirmed; refresh deployment state") from None


class ManagedSetting(ValueError):
    """Only a fixed capability code may be returned to the Manager."""


def write(p, deps, envs, state, change, rev):
    cfg = p.cfg
    require(cfg.get("runtimeWrite") is True and type(change["revision"]) is int and change["revision"] == rev)
    edits = json.loads(change["value"]) if change["key"] == "batch" else {change["key"]:change["value"]}
    require(isinstance(edits, dict) and 0 < len(edits) <= 100 and all(isinstance(v,str) for v in edits.values()))
    values = state["values"]
    if edits.keys() & workers.LIMITS.keys():
        if values["workerLimitsEnabled"]!="true" or not edits.keys() <= workers.LIMITS.keys():
            raise ManagedSetting("workerLimits")
        dep = deps["functions"]
        require(dep["spec"].get("replicas",1)>0)
        annotations = dict(dep["metadata"]["annotations"], **{REV:str(rev+1)})
        changes = workers.update(p,dep,edits,annotations)
        return patch(p,"deployment/"+dep["metadata"]["name"],dep,changes+[
            dict(op="replace",path="/metadata/annotations",value=annotations)])
    if any(key.startswith(("database.", "pooler.")) for key in edits):
        raise ManagedSetting("database")
    if edits.keys() & {"network.gateway", "networkTLS", "publicBase"}:
        raise ManagedSetting("ingress")
    if "verifyJWT" in edits and not (cfg.get("dispatcherEnv") and cfg.get("allowJWTChange")):
        raise ManagedSetting("verification")
    if any(key.startswith("services.") for key in edits):
        return service_changes(p, deps, values, edits, rev)
    role = None
    channels = {k:v for k,v in values.items() if channel(k)}
    secret = cfg["application"] + "-runtime"
    staged, mail = {}, {}

    def put(target, name, value):
        # Kubelet expands $(VAR_NAME) even in non-secret environment fields.
        require("$(" not in value and "$$" not in value)
        envs[target][name] = dict(name=name, value=value)

    def stage(name, value):
        key = "v3-" + secrets.token_hex(16)
        staged[key] = base64.b64encode(value.encode()).decode()
        return secret_ref(name, secret, key)

    for key, value in edits.items():
        if key == "objectStore":
            old = json.loads(values.get("storage","{}"))
            data = json.loads(value)
            if isinstance(data,dict) and (any(data.get(k, "") != old.get(k, "") for k in
                    ("backend","accessKeyId","endpoint","accountId","bucket","region"))
                    or data.get("secretAccessKey",{}) not in ({},{"action":""},{"action":"retain"})):
                raise ManagedSetting("storage")
            require(isinstance(data,dict) and "fileLimit" in edits and old.get("backend") in ("s3","local")
                    and data.get("backend") == old["backend"]
                    and all(data.get(k, "") == old.get(k, "") for k in ("accessKeyId","endpoint","accountId","bucket","region"))
                    and data.get("secretAccessKey",{}) in ({},{"action":""},{"action":"retain"})
                    and data.get("forcePathStyle",old["forcePathStyle"]) is old["forcePathStyle"]
                    and data.get("localPath","/var/lib/storage") == "/var/lib/storage")
            require(old["backend"] == "local" or old["secretAccessKeySet"])
            require(edits["fileLimit"].isascii() and edits["fileLimit"].isdigit() and len(edits["fileLimit"]) <= 4)
            limit = int(edits["fileLimit"]) * 1048576
            require(data.get("uploadFileSizeLimit",limit) == limit)
            protocol = data.get("s3CompatibleApi",old["s3CompatibleApi"])
            if protocol is not old["s3CompatibleApi"]:
                # Gateways must already forward signed requests without URL rewrites.
                require(type(protocol) is bool and (not protocol or cfg.get("s3ProtocolGateway") is True))
                put("storage", "S3_PROTOCOL_ENABLED", str(protocol).lower())
            continue
        if key in AUTH or channel(key) or key.startswith("mailer."):
            target = "auth"
        elif key in RT:
            target = "realtime"
        elif key.startswith("secret:") or key == "verifyJWT":
            target = "functions"
        elif key == "fileLimit":
            target = "storage"
        else:
            raise ValueError("unsupported runtime setting")
        require(target in cfg.get("runtimeRoles", ROLES) and role in (None, target))
        role = target
        require(deps[role]["spec"].get("replicas", 1) > 0)
        if key.startswith("mailer."):
            fields.apply_setting(state,key,value)
            subject, url, flag = mail_fields(key)
            data = json.loads(value)
            if flag:
                put(role, flag, str(data["enabled"]).lower())
                data = data["template"]
            content = data["body"].encode()
            require(len(content) <= 32768 and chr(0) not in data["subject"]+data["body"])
            filename = hashlib.sha256(content).hexdigest() + ".html"
            mail[mail_path(cfg,filename)] = content
            put(role, subject, data["subject"])
            put(role, url, cfg["mailOrigin"]+"/"+filename)
            continue
        if channel(key):
            prior = json.loads(channels.get(key, "{}"))
            if key == "captcha" and prior.get("secretSet"):
                incoming = json.loads(value)
                if prior.get("provider") != incoming.get("provider"):
                    require(incoming.get("secret",{}).get("action") in ("replace","remove"))
            slot = "password" if key == "smtp" else "secret"
            if prior.get(slot+"Set"):
                state.setdefault("private", {})[key] = "present"
            before = fields.channel_environment(dict(values={key:channels[key]},private={key:"present"})) if key in channels else {}
            fields.apply_setting(state, key, value)
            channels[key] = values[key]
            new = json.loads(channels[key])
            raw = json.loads(value)
            # A disabled channel cannot retain orphaned credentials outside its pod.
            if not new["enabled"]:
                new[slot+"Set"] = False
                channels[key] = json.dumps(new)
            marker = secrets.token_hex(32)
            after = fields.channel_environment(dict(values={key:channels[key],"publicBase":cfg["api"]},
                                                    private={key:marker}))
            for name in before.keys() - after.keys():
                envs[role].pop(name, None)
            for name, val in after.items():
                if val == marker:
                    if raw.get(slot,{}).get("action") == "replace":
                        envs[role][name] = stage(name,state["private"][key])
                    elif new[slot+"Set"]:
                        require(envs[role][name]["valueFrom"]["secretKeyRef"]["name"] == secret)
                    else:
                        envs[role].pop(name,None)
                else:
                    put(role,name,val.replace("$$","$"))
            continue
        fields.apply_setting(state,key,value)
        if key in AUTH:
            put(role,"GOTRUE_"+AUTH[key][0],invert(value) if key in INVERT else value)
        elif key in RT:
            put(role,RT[key][1],value)
        elif key == "fileLimit":
            put(role,"FILE_SIZE_LIMIT",str(int(value)*1048576))
        elif key == "verifyJWT":
            require(cfg.get("dispatcherEnv") and cfg.get("allowJWTChange"))
            put(role,"HA_VERIFY_JWT",value)
        else:
            require(cfg.get("dispatcherEnv"))
            name = PREFIX + key[7:]
            if value:
                envs[role][name] = stage(name,value)
            else:
                envs[role].pop(name)
    require(role and len(json.dumps(channels)) < 48000)
    require(len(json.dumps(values).encode()) < 170000)
    publish_mail(mail)
    dep = deps[role]
    if staged or any(channel(k) or k.startswith("secret:") for k in edits):
        sec = p.get("secret/"+secret)
        validate(sec,cfg,secret)
        require(sec["type"] == "Opaque")
        # Keep all references used by the preceding rollout. Collect abandoned keys only
        # after all earlier replicas have converged. New keys have unpredictable names.
        used = set()
        for deployment in (deps[k] for k in ROLES):
            for entry in deployment["spec"]["template"]["spec"]["containers"][0]["env"]:
                ref = entry.get("valueFrom",{}).get("secretKeyRef",{})
                if ref.get("name") == secret:
                    used.add(ref["key"])
        old = sec.get("data") or {}
        require(used <= old.keys())
        data = {k:v for k,v in old.items() if k in used or not re.fullmatch("v3-[a-f0-9]{32}", k)}
        data.update(staged)
        if data != old:
            patch(p,"secret/"+secret,sec,[dict(op="add",path="/data",value=data)])
    annotations = dict(dep["metadata"]["annotations"], **{REV:str(rev+1)})
    if role == "auth":
        annotations[CHANNELS] = json.dumps(channels)
    patch(p, "deployment/"+dep["metadata"]["name"], dep, [
        dict(op="replace",path="/metadata/annotations",value=annotations),
        dict(op="add",path="/spec/template/spec/containers/0/env",value=list(envs[role].values()))])


class StaleRevision(ValueError):
    pass


def handle(p, req):
    with p.lock:
        deps, envs, rev, applied = read(p)
        state = snapshot(p.cfg, deps, envs)
        if req.get("change") is not None:
            if req["change"].get("revision") != rev:
                raise StaleRevision()
            require(applied)
            write(p,deps,envs,state,req["change"],rev)
            deps, envs, current, applied = read(p)
            require(current == rev+1)
            rev = current
            state = snapshot(p.cfg,deps,envs)
        return dict(settings=dict(revision=rev, applied=rev if applied else rev-1,
                                  values=state["values"], secrets=sorted(state["secrets"])))

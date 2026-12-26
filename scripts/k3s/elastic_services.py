"""Single-node Supabase service containers. Only PostgreSQL exposes a database port."""
import base64
import hashlib
import hmac
import json
import secrets
import re
import os
import stat
from urllib.parse import urlsplit
import time

IMAGES = {"auth": "supabase/gotrue:v2.189.0", "storage": "supabase/storage-api:v1.60.4",
          "realtime": "supabase/realtime:v2.102.3"}
SOCIAL_AUTH = "supabase/gotrue:v2.199.0"
PORTS = {"auth": 9999, "storage": 5000, "realtime": 4000}
STORAGE_TENANT = "stub"


def sign(key, role):
    def enc(data):
        return base64.urlsafe_b64encode(data).rstrip(b"=")
    now = int(time.time())
    payload = json.dumps(dict(iss="supabase-manager", role=role, iat=now, exp=now+31536000)).encode()
    body = enc(b'{"alg":"HS256","typ":"JWT"}') + b"." + enc(payload)
    return body+b"."+enc(hmac.digest(key, body, hashlib.sha256))


def credentials(data):
    jwt = data["PGRST_JWT_SECRET"]
    data.update(anon=sign(jwt, "anon"), service=sign(jwt, "service_role"),
                realtimeKey=secrets.token_urlsafe(12).encode(), base=secrets.token_urlsafe(64).encode())
    for role in ("auth", "storage"):
        password = secrets.token_hex(32)
        user = "supabase_"+role+"_admin"
        data[role+"URI"] = f"postgres://{user}:{password}@127.0.0.1:5432/postgres?sslmode=disable".encode()
        data["roles.sql"] += f"ALTER ROLE {user} PASSWORD '{password}';".encode()


def options(args):
    site = getattr(args,"social_site_origin",None)
    linking = getattr(args,"manual_linking",False)
    signup = getattr(args,"allow_signup",False)
    files = getattr(args,"s3_files",None)
    if not (site or files or linking or signup):
        return {}
    if not args.init_supabase or ((signup or linking) and not site):
        raise ValueError("application options require --init-supabase and social options require --social-site-origin")
    if site:
        url = urlsplit(site)
        if (not re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]+)?",site) or not url.hostname
                or url.port==0 or not args.project_origin):
            raise ValueError("expected HTTPS social site origin")
    return dict(site=site, linking=linking, signup=signup, shared=bool(files))


def shared_files(directory):
    data = {}
    for key in ("GLOBAL_S3_ENDPOINT","GLOBAL_S3_BUCKET","REGION","AWS_ACCESS_KEY_ID","AWS_SECRET_ACCESS_KEY","ca.crt"):
        if key=="ca.crt" and not (directory/key).exists():
            continue
        with os.fdopen(os.open(directory/key,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK),"rb") as f:
            info = os.fstat(f.fileno())
            value = f.read(65537)
            if (not stat.S_ISREG(info.st_mode) or info.st_uid!=os.geteuid() or info.st_mode & 0o077
                    or not 0<len(value)<=65536 or b"\0" in value or
                    (key!="ca.crt" and (value.strip()!=value or b"\n" in value))):
                raise ValueError("invalid private S3 input: "+key)
            data[key] = value
    endpoint = data["GLOBAL_S3_ENDPOINT"].decode()
    if (not re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]+)?",endpoint) or not urlsplit(endpoint).hostname
            or urlsplit(endpoint).port==0 or not re.fullmatch(rb"[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]",data["GLOBAL_S3_BUCKET"])
            or not re.fullmatch(rb"[a-z0-9][a-z0-9-]{0,61}",data["REGION"])):
        raise ValueError("invalid S3 endpoint, bucket or region")
    return {k:base64.b64encode(v).decode() for k,v in data.items()}


def attach(pod, keys, name, origin, config=None, restoring=False):
    config = config or {}
    db = pod["containers"].pop()
    db.update(restartPolicy="Always", startupProbe={
        "exec":{"command":["sh", "-ec", "test ! -e /store/first && pg_isready -h /tmp -U postgres"]},
        "periodSeconds":2, "failureThreshold":90})
    pod["initContainers"] = [db]
    pod["enableServiceLinks"] = False

    def add(role, values, refs, path=None):
        env = [dict(name=k, value=v) for k,v in values.items()]
        env.extend(dict(name=k, valueFrom=dict(secretKeyRef=dict(name=keys, key=v))) for k,v in refs.items())
        port = PORTS[role]
        probe = dict(httpGet=dict(port=port, path=path)) if path else dict(tcpSocket=dict(port=port))
        item = dict(name=role, image=IMAGES[role], imagePullPolicy="Never", env=env,
                    securityContext=dict(allowPrivilegeEscalation=False),
                    resources=dict(requests=dict(cpu="150m", memory="256Mi")),
                    readinessProbe=dict(probe, periodSeconds=4, timeoutSeconds=3))
        pod["containers"].append(item)
        return item

    auth = add("auth", dict(GOTRUE_API_HOST="0.0.0.0", GOTRUE_API_PORT="9999", API_EXTERNAL_URL=origin,
        GOTRUE_DB_DRIVER="postgres", GOTRUE_SITE_URL=origin, GOTRUE_DISABLE_SIGNUP="true",
        GOTRUE_JWT_ADMIN_ROLES="service_role", GOTRUE_JWT_AUD="authenticated",
        GOTRUE_JWT_DEFAULT_GROUP_NAME="authenticated", GOTRUE_JWT_EXP="3600", GOTRUE_JWT_ISSUER=origin),
        dict(GOTRUE_DB_DATABASE_URL="authURI", GOTRUE_JWT_SECRET="PGRST_JWT_SECRET"), "/health")
    if config.get("site"):
        auth["image"] = SOCIAL_AUTH
        site = config["site"]
        overrides = dict(API_EXTERNAL_URL=origin+"/auth/v1",GOTRUE_SITE_URL=site,
                         GOTRUE_DISABLE_SIGNUP=str(not config["signup"]).lower(),
                         GOTRUE_SECURITY_MANUAL_LINKING_ENABLED=str(config["linking"]).lower(),
                         GOTRUE_URI_ALLOW_LIST=site+"/auth/callback"+(","+site+"/auth/link/callback" if config["linking"] else ""))
        auth["env"] = [v for v in auth["env"] if v["name"] not in overrides]
        auth["env"].extend(dict(name=k,value=v) for k,v in overrides.items())
    if config.get("shared") or not restoring:
        values = dict(POSTGREST_URL="http://"+name+"-rest:3000", STORAGE_PUBLIC_URL=origin,
                      FILE_SIZE_LIMIT="52428800", TENANT_ID=STORAGE_TENANT, ENABLE_IMAGE_TRANSFORMATION="false")
        if config.get("shared"):
            values.update(STORAGE_BACKEND="s3",GLOBAL_S3_FORCE_PATH_STYLE="true",
                          AWS_EC2_METADATA_DISABLED="true",S3_PROTOCOL_ENABLED="false")
        else:
            values.update(STORAGE_BACKEND="file", GLOBAL_S3_BUCKET="local",
                          FILE_STORAGE_BACKEND_PATH="/var/lib/storage", REGION="local")
        storage = add("storage",values,dict(ANON_KEY="anon",SERVICE_KEY="service",
            AUTH_JWT_SECRET="PGRST_JWT_SECRET",DATABASE_URL="storageURI"),"/status")
        if config.get("shared"):
            for field in ("GLOBAL_S3_ENDPOINT","GLOBAL_S3_BUCKET","REGION","AWS_ACCESS_KEY_ID","AWS_SECRET_ACCESS_KEY"):
                storage["env"].append(dict(name=field,valueFrom=dict(secretKeyRef=dict(name=name+"-s3",key=field))))
            if config.get("ca"):
                storage["env"].append(dict(name="NODE_EXTRA_CA_CERTS",value="/s3/ca.crt"))
                pod["volumes"].append(dict(name="s3-ca",secret=dict(secretName=name+"-s3",
                    items=[dict(key="ca.crt",path="ca.crt")])))
                storage["volumeMounts"]=[dict(name="s3-ca",mountPath="/s3",readOnly=True)]
        else:
            storage["volumeMounts"]=[dict(name="data",subPath="objects",mountPath="/var/lib/storage")]
    add("realtime", dict(PORT="4000", DB_HOST="127.0.0.1", DB_PORT="5432", DB_USER="supabase_admin",
        DB_NAME="postgres", DB_AFTER_CONNECT_QUERY="SET search_path TO _realtime", ERL_AFLAGS="-proto_dist inet_tcp +S 2",
        DNS_NODES="''", RLIMIT_NOFILE="10000", APP_NAME="realtime", SEED_SELF_HOST="true",
        RUN_JANITOR="true", DISABLE_HEALTHCHECK_LOGGING="true"), dict(DB_PASSWORD="admin",
        DB_ENC_KEY="realtimeKey", API_JWT_SECRET="PGRST_JWT_SECRET", METRICS_JWT_SECRET="PGRST_JWT_SECRET",
        SECRET_KEY_BASE="base"))

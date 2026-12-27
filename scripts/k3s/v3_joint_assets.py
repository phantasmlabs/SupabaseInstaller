"""Capture V3 application identity, immutable inputs and isolated Manager state."""
import base64
from contextlib import closing, contextmanager
import hashlib
import hmac
import json
from pathlib import Path
import re
import sqlite3
import stat
import subprocess
import time
import tempfile

from compute import require, unique
import elastic_pg
import standard_credentials
import v3_archive
import v3_relocate
import workloads


def encoded(obj):
    return json.dumps(obj,sort_keys=True,separators=(",",":"),allow_nan=False).encode()


def private(path):
    require(path.is_absolute() and path.resolve(strict=True)==path,"linked or relative input")
    v3_archive._private(path)
    return path


def database_pin(path, binding_path, master):
    if path!=standard_credentials.DATABASE:
        info = private(path).stat()
        return info.st_dev,info.st_ino
    root = standard_credentials.CONFIG
    require(binding_path==root/"binding","unexpected DynamicUser binding")
    original = private(root/"master").read_bytes()
    require(hmac.compare_digest(original,base64.b64encode(master)),"Manager master key conflict")
    return standard_credentials.live_catalog(private(binding_path).read_bytes(),
                                             private(root/"token").read_bytes(),original)


@contextmanager
def live_database(a, master, *, reserve=False):
    pin = database_pin(a.database,a.binding,master)
    def guard():
        require(pin==database_pin(a.database,a.binding,master),"Manager database or service changed")
    mode = "rw" if reserve else "ro"
    with closing(sqlite3.connect(a.database.as_uri()+"?mode="+mode,uri=True,timeout=0)) as db:
        db.execute("PRAGMA trusted_schema=OFF")
        guard()
        yield db,guard
    guard()


def keys(paths):
    values = [base64.b64decode(private(p).read_bytes().removesuffix(b"\n"),validate=True) for p in paths]
    require(len(set(values))==3 and all(len(k)==32 and any(k) for k in values),"independent keys required")
    return values


def manager(binary,cmd,key,*paths,db=None,output=None):
    env = dict(PATH="/usr/local/bin:/usr/bin:/bin",LC_ALL="C")
    if db:
        env["MANAGER_DATABASE_PATH"] = str(db)
    if cmd.endswith("-control-plane"):
        key = base64.b64encode(key)+b"\n"
    result = subprocess.run([str(binary),cmd,*map(str,paths)],input=key,env=env,
                            stdout=output or subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=3600)
    require(result.returncode==0,"Manager rejected "+cmd)


def binding(cfg,r,token,binding_path=None):
    expected = dict(cluster=r["identity"]["cluster"],name=r["name"],namespace=r["namespace"],
                    operation=r["operation"])
    token_path = Path(cfg["tokenFile"])
    # Standard Manager reads a transient systemd projection. An offline
    # operator can verify the original private file from the same binding.
    if token_path==standard_credentials.DIRECTORY/"token" and binding_path:
        require(binding_path.name=="binding","expected standard Manager binding")
        try:
            st = token_path.lstat()
        except FileNotFoundError:
            pass
        else:
            require(stat.S_ISREG(st.st_mode) and st.st_nlink==1 and token_path.resolve()==token_path,
                    "invalid systemd projection")
            if st.st_mode & 0o077:
                require(binding_path==Path("/etc/sbi-standard-manager/binding") and
                        standard_credentials.matches("token",token),"systemd credential conflict")
            else:
                require(hmac.compare_digest(token_path.read_bytes(),token),"systemd credential conflict")
        token_path = binding_path.with_name("token")
    require(all(cfg[k]==v for k,v in expected.items()) and token==private(token_path).read_bytes(),
            "Manager project or token mismatch")
    fields = [cfg[k] for k in ("cluster","namespace","name","api","site","operation")]
    require(all(isinstance(k,str) and k.isascii() for k in fields),"invalid binding fields")
    return hashlib.sha256(encoded(fields)+token).hexdigest()


def dbcheck(db,assets):
    identity = "ha.k3s-"+assets["binding"]["operation"]
    row = db.execute("SELECT fingerprint FROM k3s_social_bindings WHERE id=?",(identity,)).fetchall()
    require(row==[(bytes.fromhex(assets["fingerprint"]),)],"foreign Manager catalog")
    require(not db.execute("SELECT 1 FROM operations WHERE status IN ('QUEUED','RUNNING','ROLLING_BACK') LIMIT 1").fetchone(),
            "unfinished Manager operations")
    return identity


def isolated(binary,root,assets,control,master):
    directory = root/"control"
    manager(binary,"restore-control-plane",control,root/"manager.enc",directory)
    path = private(directory/"manager.db")
    with closing(sqlite3.connect(path.as_uri()+"?mode=ro",uri=True)) as db:
        identity = dbcheck(db,assets)
        require(db.execute("SELECT isolated FROM region_recovery_isolation").fetchall()==[(1,)]
                and not db.execute("SELECT 1 FROM sessions LIMIT 1").fetchone(),"Manager not isolated")
    manager(binary,"joint-check-manager",master,path,identity)


def collect(call,r,binding_path,tenant,bucket):
    prefix = r["name"]+"-"
    cfg = json.loads(private(binding_path).read_bytes(),object_pairs_hook=unique)
    roles = ("functions","storage","auth","rest","realtime")
    deployments = v3_relocate._objects(call,{"deployment/"+prefix+role for role in roles})
    import realtime_pair
    if r.get("realtimePair",{}).get("phase")=="paired":
        realtime_pair.verify_active(call,r)
    else:
        realtime_pair.maintenance(call,r,deployments["deployment/"+prefix+"realtime"])
    refs = {"secret/"+prefix+name for name in ("pg-keys","api","s3","auth-keys","storage-keys","realtime-keys")}
    versions = {}
    runtime = set()
    functions = deployments["deployment/"+prefix+"functions"]
    history = json.loads(functions["metadata"]["annotations"].get("sbi.local/function-history","{}"),
                         object_pairs_hook=unique)
    previous = history.get("previous",{})
    import v3_worker_limits as limits
    saved,_,variables = limits.archive(functions,r["name"])
    refs.update("secret/"+name for name in variables)
    refs.update("configmap/"+ref for group in saved["deleted"].values() for ref in group)
    for name,config in previous.items():
        require(re.fullmatch(workloads.LABEL,name) and re.fullmatch(re.escape(prefix)+"fn-[0-9a-f]{16}",config),
                "invalid rollback pointer")
        refs.add("configmap/"+config)
    for role in roles:
        obj = deployments["deployment/"+prefix+role]
        meta,spec,status = obj["metadata"],obj["spec"],obj["status"]
        require(meta["namespace"]==r["namespace"] and meta["annotations"][elastic_pg.OWNER]==r["operation"]
                and status["observedGeneration"]==meta["generation"] and spec["replicas"]>0
                and all(status[k]==spec["replicas"] for k in ("replicas","readyReplicas","updatedReplicas")),
                "application rollout or foreign deployment")
        pod = spec["template"]["spec"]
        versions[role] = dict(uid=meta["uid"],generation=meta["generation"],
                              template=hashlib.sha256(encoded(spec["template"])).hexdigest(),
                              annotations=meta["annotations"])
        for volume in pod.get("volumes",[]):
            if "configMap" in volume:
                refs.add("configmap/"+volume["configMap"]["name"])
            if "secret" in volume:
                refs.add("secret/"+volume["secret"]["secretName"])
        for c in pod["containers"]:
            require(not c.get("envFrom"),"unsupported environment reference")
            for env in c.get("env",[]):
                ref = env.get("valueFrom",{}).get("secretKeyRef")
                if ref:
                    refs.add("secret/"+ref["name"])
                    if ref["name"]==prefix+"runtime":
                        runtime.add(ref["key"])
    resources = v3_relocate._objects(call,refs)
    inputs = {}
    for ref,obj in resources.items():
        meta = obj["metadata"]
        require(meta["namespace"]==r["namespace"] and not obj.get("binaryData"),"foreign input")
        owner = meta.get("annotations",{}).get(elastic_pg.OWNER)
        if ref.startswith("configmap/"+prefix+"fn-"):
            # Historical project_worker maps have managed labels instead of an
            # installation annotation. Pin the owned deployment, name and content.
            labels = meta.get("labels",{})
            require(owner==r["operation"] or (owner is None and
                    labels.get("app.kubernetes.io/instance")==r["name"] and
                    labels.get("app.kubernetes.io/component")=="functions" and
                    labels.get("app.kubernetes.io/managed-by")=="supabase-manager"),
                    "unowned function configuration")
            require(meta["name"]==prefix+"fn-"+hashlib.sha256(encoded(obj["data"])).hexdigest()[:16],
                    "function digest conflict")
        else:
            require(owner==r["operation"],"foreign resource")
        if ref.startswith("secret/"+prefix+"wv-"):
            require(meta["name"] in variables and obj["type"]=="Opaque" and
                    meta["annotations"]["sbi.local/variable"]==variables[meta["name"]] and
                    set(obj["data"])=={"value"} and not meta.get("ownerReferences"),"unregistered variable")
        if ref=="secret/"+prefix+"runtime":
            require(runtime and obj["type"]=="Opaque" and runtime<=obj["data"].keys(),"missing runtime credentials")
            inputs[ref] = dict(uid=meta["uid"],revision=meta["resourceVersion"],
                               data={k:obj["data"][k] for k in runtime})
        else:
            require(obj.get("immutable") is True,"mutable input")
            inputs[ref] = dict(uid=meta["uid"],data=obj["data"])
    pg = inputs["secret/"+prefix+"pg-keys"]
    require(pg["uid"]==r["keysUID"],"replaced database credentials")
    data = pg["data"]
    for k in ("api","auth-keys","storage-keys","realtime-keys"):
        app = inputs["secret/"+prefix+k]["data"]
        for field in ("PGRST_JWT_SECRET","service","anon","ca.crt","realtimeKey","base"):
            if field in app:
                require(hmac.compare_digest(app[field],data[field]),"application credential conflict")
    token = base64.b64decode(data["service"],validate=True)
    fingerprint = binding(cfg,r,token,binding_path)
    signing = base64.b64decode(data["PGRST_JWT_SECRET"],validate=True)
    body,sig = token.rsplit(b".",1)
    claims = json.loads(base64.urlsafe_b64decode(body.split(b".")[1]+b"==="))
    require(hmac.compare_digest(sig,base64.urlsafe_b64encode(hmac.digest(signing,body,"sha256")).rstrip(b"="))
            and claims["role"]=="service_role" and claims["exp"]>time.time(),"invalid service token")
    fn = deployments["deployment/"+prefix+"functions"]["spec"]["template"]["spec"]
    source, = [v["configMap"]["name"] for v in fn["volumes"] if v["name"]=="source"]
    files = inputs["configmap/"+source]["data"]
    require(not history or history["current"]==source,"stale function history")
    for name,group in saved["deleted"].items():
        require(name+".index.ts" not in files and name not in previous and
                all(name+".index.ts" in inputs["configmap/"+ref]["data"] for ref in group),"missing deleted function")
    for name,config in previous.items():
        require(name+".index.ts" in files and name+".index.ts" in inputs["configmap/"+config]["data"],
                "rollback source missing")
    digest = hashlib.sha256(encoded(files)).hexdigest()
    require(source==prefix+"fn-"+digest[:16] and "main.index.ts" in files,"function version mismatch")
    mounts = {m["subPath"]:m["mountPath"] for m in fn["containers"][0]["volumeMounts"] if m["name"]=="source"}
    require(mounts=={k:"/home/deno/functions/"+k.replace(".","/",1) for k in files},"function mount drift")
    s3 = inputs["secret/"+prefix+"s3"]["data"]
    def value(k):
        return base64.b64decode(s3[k],validate=True)
    storage = deployments["deployment/"+prefix+"storage"]["spec"]["template"]["spec"]["containers"][0]
    labels = [e.get("value") for e in storage["env"] if e["name"]=="TENANT_ID"]
    require(labels==[tenant] and re.fullmatch("[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}",tenant)
            and value("GLOBAL_S3_BUCKET").decode()==bucket,"foreign Storage tenant or bucket")
    endpoint = dict(tenant=tenant,bucket=bucket,endpoint=value("GLOBAL_S3_ENDPOINT").decode(),
                    region=value("REGION").decode(),access=hashlib.sha256(value("AWS_ACCESS_KEY_ID")).hexdigest(),
                    secret=hashlib.sha256(value("AWS_SECRET_ACCESS_KEY")).hexdigest())
    return dict(binding=cfg,fingerprint=fingerprint,versions=versions,inputs=inputs,storage=endpoint,
                functions=dict(config=source,sha256=digest,previous=previous,template=fn))


def materialize(root,assets):
    functions = root/"functions"
    functions.mkdir(mode=0o700)
    files = assets["inputs"]["configmap/"+assets["functions"]["config"]]["data"]
    for key,content in files.items():
        if key=="main.index.ts":
            continue
        name,module = key.split(".",1)
        require(re.fullmatch(workloads.LABEL,name) and name not in ("main","health")
                and re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_-]{0,62}\.ts",module),"unsafe function path")
        directory = functions/name
        directory.mkdir(mode=0o700,exist_ok=True)
        with (directory/module).open("xb") as f:
            f.write(content.encode())
    rendered = workloads.render(assets["binding"]["namespace"],assets["binding"]["name"],"unused",functions,controlled=True)["items"]
    if rendered[0]["data"]!=files:
        import v3_worker_limits as limits
        source = files["main.index.ts"]
        values = {}
        for key in limits.LIMITS:
            matches = re.findall(key+r":([0-9]+)",source)
            require(len(matches)==1,"function limit missing or ambiguous")
            values[key] = matches[0]
        rendered[0]["data"]["main.index.ts"] = limits.render(limits.checked(files,values),values)
    require(rendered[0]["data"]==files,"function payload or dispatcher mismatch")


def seal_inputs(binary,root,control,item,snapshot):
    # Only this inner ciphertext goes into the outer archive. The independent
    # control key never travels with the bundle or the Manager master key.
    with tempfile.NamedTemporaryFile(dir=root) as src, (root/"credentials.enc").open("xb") as dst:
        src.write(encoded(dict(identity=item["identity"],ref=item["ref"],assets=snapshot)))
        src.flush()
        manager(binary,"joint-seal",control,Path(src.name),output=dst)
    require(open_inputs(binary,root,control,item)==snapshot,"credential readback failed")


def open_inputs(binary,root,control,item):
    with tempfile.TemporaryFile(dir=root) as dst:
        manager(binary,"joint-open",control,private(root/"credentials.enc"),output=dst)
        dst.seek(0)
        data = json.load(dst,object_pairs_hook=unique)
    require(data["identity"]==item["identity"] and data["ref"]==item["ref"],"foreign credential archive")
    return data["assets"]

#!/usr/bin/env python3
"""Render private K3s workloads without cluster access, credentials or image pulls."""

import argparse
import hashlib
import json
import re
import sys
from pathlib import Path

REST_IMAGE = "postgrest/postgrest:v14.12"
FUNCTIONS_IMAGE = "supabase/edge-runtime:v1.74.0"
# The base install remains reproducible. Only the release path selects the
# second build, after proving both platform digests on every candidate host.
APP_PAIRS = {"rest": (REST_IMAGE, "postgrest/postgrest:v14.18"),
             "functions": (FUNCTIONS_IMAGE, "supabase/edge-runtime:v1.79.2")}
LABEL = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
MAX_SOURCE = 16 << 10
# Only the controlled Worker and joint restore use the larger format.
WORKER_SOURCE = 256 << 10
WORKER_FILES = 65
WORKER_PROJECT = 768 << 10


def bundle_size(files):
    header = 5 if len(files)>1 else 0
    return header + sum(len(text.encode()) + (len(name)+2 if header else 0)
                        for name,text in files.items())

# Keep the standalone, offline renderer independent of a Go toolchain. The
# parity test compares this dispatcher with the authenticated HA worker.
DISPATCHER = r"""const allowed = new Set(__NAMES__)
const encoder = new TextEncoder()
const decoder = new TextDecoder("utf-8",{fatal:true})
async function importVerifier(){
 const secret = Deno.env.get("HA_EDGE_JWT_SECRET")
 if(!secret || !/^[A-Za-z0-9_-]{43}$/.test(secret)) throw new Error("missing verifier")
 return await crypto.subtle.importKey("raw",encoder.encode(secret),
  {name:"HMAC",hash:"SHA-256"},false,["verify"])
}
const verifier = await importVerifier()
function decodePart(raw){
 if(!/^[A-Za-z0-9_-]+$/.test(raw)) throw new Error("invalid encoding")
 const base64 = raw.replaceAll("-","+").replaceAll("_","/")
 const value = atob(base64)
 if(btoa(value).replace(/=+$/,"")!==base64) throw new Error("invalid encoding")
 return Uint8Array.from(value,c=>c.charCodeAt(0))
}
async function authorized(req){
 try {
  const auth = req.headers.get("authorization")
  if(!auth || auth.length>8192 || !/^Bearer /i.test(auth)) return false
  const parts = auth.slice(7).split(".")
  if(parts.length!==3) return false
  const [header,body,signature]=parts
  const sig=decodePart(signature)
  if(sig.length!==32 || !await crypto.subtle.verify("HMAC",verifier,sig,encoder.encode(header+"."+body))) return false
  const h=JSON.parse(decoder.decode(decodePart(header)))
  if(h.alg!=="HS256" || (h.typ!==undefined && h.typ!=="JWT") ||
     h.crit!==undefined || h.b64!==undefined) return false
  const c=JSON.parse(decoder.decode(decodePart(body)))
  const now=Math.floor(Date.now()/1000)
  if(!Number.isSafeInteger(c.exp) || c.exp<=now) return false
  for(const t of [c.iat,c.nbf]){
   if(t!==undefined && (!Number.isSafeInteger(t) || t>now)) return false
  }
  if(c.role==="authenticated"){
   return c.aud==="authenticated" && typeof c.sub==="string" && c.sub.trim().length>0
  }
  return (c.role==="anon" || c.role==="service_role") && c.iss==="supabase-manager"
 } catch { return false }
}
Deno.serve({hostname:"0.0.0.0",port:9000}, async req => {
 const path = new URL(req.url).pathname
 if (req.method === "GET" && path === "/health") return new Response("ok")
 const name = path.split("/")[1]
 if (!allowed.has(name)) return new Response(null,{status:404})
 if(!await authorized(req)) return new Response("Unauthorized",{
  status:401,headers:{"www-authenticate":"Bearer","cache-control":"no-store"}
 })
 try {
  const worker = await EdgeRuntime.userWorkers.create({
   servicePath: "/home/deno/functions/"+name, memoryLimitMb:150,
   workerTimeoutMs:60000, noModuleCache:false, importMapPath:null, envVars:[]
  })
  return await worker.fetch(req)
 } catch { return new Response(null,{status:502}) }
})
"""


def _sources(root, *, controlled=False):
    limit, count = (WORKER_SOURCE, WORKER_FILES) if controlled else (MAX_SOURCE, 16)
    total = 0
    data = {}
    names = []
    if root is not None:
        directory = Path(root)
        if directory.is_symlink() or not directory.is_dir():
            raise ValueError("expected a local functions directory")
        for fn in sorted(directory.iterdir()):
            if (fn.is_symlink() or not fn.is_dir() or not re.fullmatch(LABEL, fn.name)
                    or fn.name in ("main", "health") or len(names) >= 8):
                raise ValueError("expected at most eight named HA function directories")
            names.append(fn.name)
            files = sorted(fn.iterdir())
            if not 1 <= len(files) <= count or fn / "index.ts" not in files:
                raise ValueError(f"each function requires index.ts and at most {count-1} helper modules")
            modules = {}
            remaining = limit
            for module in files:
                if (module.is_symlink() or not module.is_file() or
                        not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_-]{0,62}\.ts", module.name)):
                    raise ValueError("expected regular .ts files")
                with module.open("rb") as stream:
                    raw = stream.read(remaining + 1)
                remaining -= len(raw)
                if remaining < 0 or b"\0" in raw or not raw.decode().strip():
                    raise ValueError("invalid or oversized function source")
                modules[module.name] = raw.decode()
            size = bundle_size(modules)
            total += size
            if size > limit or total > WORKER_PROJECT:
                raise ValueError("function or project source budget exceeded")
            data.update({fn.name+"."+name: text for name,text in modules.items()})
    data["main.index.ts"] = DISPATCHER.replace("__NAMES__", json.dumps(names, separators=(",", ":")))
    return data


def _secret_env(secret, key, name=None):
    return {"name": name or key, "valueFrom": {"secretKeyRef": {"name": secret, "key": key}}}


def _env(**values):
    return [{"name": key, "value": str(value)} for key, value in values.items()]


def _rest(secret, pool):
    wait, idle = (1, 10) if pool >= 16 else (2, 15) if pool >= 8 else (4, 30)
    env = [_secret_env(secret, key) for key in ("PGRST_DB_URI", "PGRST_JWT_SECRET")]
    env += _env(GHCRTS="-N2 -A4m -qg", PGRST_DB_ANON_ROLE="anon", PGRST_DB_SCHEMAS="public",
                PGRST_ADMIN_SERVER_PORT=3001, PGRST_DB_POOL=pool, PGRST_DB_POOL_ACQUISITION_TIMEOUT=wait,
                PGRST_DB_POOL_MAX_IDLETIME=idle, PGRST_DB_POOL_MAX_LIFETIME=1800)
    ca = "pg-ca.crt"
    return ({"image": REST_IMAGE, "command": ["postgrest"], "env": env,
             "volumeMounts": [{"name": "ca", "mountPath": "/etc/" + ca, "subPath": ca, "readOnly": True}]},
            {"name": "ca", "secret": {"secretName": secret, "items": [{"key": ca, "path": ca}]}})


def _functions(secret, config):
    mounts = []
    for key in sorted(config["data"]):
        fn, module = key.split(".", 1)
        mounts.append({"name": "source", "subPath": key, "readOnly": True,
                       "mountPath": f"/home/deno/functions/{fn}/{module}"})
    return ({"image": FUNCTIONS_IMAGE, "command": ["/usr/local/bin/edge-runtime"],
             "args": ["start", "--main-service", "/home/deno/functions/main"],
             "env": _env(HOME="/tmp", DENO_DIR="/tmp/deno") +
                    [_secret_env(secret, "PGRST_JWT_SECRET", "HA_EDGE_JWT_SECRET")],
             "volumeMounts": mounts},
            {"name": "source", "configMap": {"name": config["metadata"]["name"]}})


def _probe(port, path, failures):
    return {"httpGet": {"port": port, "path": path}, "periodSeconds": 5,
            "timeoutSeconds": 3, "failureThreshold": failures}


def _pair(namespace, name, component, replicas, workload):
    container, volume = workload
    rest = component == "rest"
    port = 3000 if rest else 9000
    live = (3001, "/live") if rest else (9000, "/health")
    ready = (3001, "/ready") if rest else live
    labels = {"app.kubernetes.io/instance": name, "app.kubernetes.io/component": component,
              "app.kubernetes.io/managed-by": "supabase-manager"}
    metadata = {"name": name + "-" + component, "namespace": namespace, "labels": labels}
    container["volumeMounts"].append({"name": "tmp", "mountPath": "/tmp"})
    container.update(name=component, imagePullPolicy="Never",
                     ports=[{"name": "http", "containerPort": port}],
                     startupProbe=_probe(*live, 30), readinessProbe=_probe(*ready, 2),
                     livenessProbe=_probe(*live, 6),
                     securityContext={"readOnlyRootFilesystem": True, "allowPrivilegeEscalation": False,
                                      "capabilities": {"drop": ["ALL"]}},
                     resources={"requests": {"cpu": "100m", "memory": "128Mi" if rest else "256Mi"}})
    pod = {
        "automountServiceAccountToken": False, "enableServiceLinks": False, "terminationGracePeriodSeconds": 65,
        "securityContext": {"runAsNonRoot": True, "runAsUser": 10001, "runAsGroup": 10001,
                            "seccompProfile": {"type": "RuntimeDefault"}},
        "containers": [container],
        "volumes": [volume, {"name": "tmp", "emptyDir": {"medium": "Memory", "sizeLimit": "64Mi"}}],
        "topologySpreadConstraints": [{"topologyKey": "kubernetes.io/hostname", "maxSkew": 1,
                                       "whenUnsatisfiable": "ScheduleAnyway", "labelSelector": {"matchLabels": labels}}],
    }
    return [
        {"apiVersion": "v1", "kind": "Service", "metadata": metadata,
         "spec": {"type": "ClusterIP", "selector": labels,
                  "ports": [{"port": port, "name": "http", "targetPort": "http"}]}},
        {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata,
         "spec": {"replicas": replicas, "minReadySeconds": 5, "revisionHistoryLimit": 3,
                  "selector": {"matchLabels": labels},
                  "strategy": {"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 1, "maxUnavailable": 0}},
                  "template": {"metadata": {"labels": labels}, "spec": pod}}},
    ]


def render(namespace, name, secret, functions_dir=None, rest_replicas=1, functions_replicas=1, pool=8, *, controlled=False):
    if not all(re.fullmatch(LABEL, token) for token in (namespace, name, secret)):
        raise ValueError("namespace, name and secret must be lowercase DNS labels")
    if not name[0].isalpha() or len(name) > 43:
        raise ValueError("name must start with a letter and contain at most 43 characters")
    for value, limit in ((rest_replicas, 100), (functions_replicas, 100), (pool, 100000)):
        if type(value) is not int or not 1 <= value <= limit:
            raise ValueError("replicas must be 1..100 and pool must be 1..100000")
    sources = _sources(functions_dir, controlled=controlled)
    digest = hashlib.sha256(json.dumps(sources, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    config = {"apiVersion": "v1", "kind": "ConfigMap", "immutable": True, "data": sources,
              "metadata": {"name": name + "-fn-" + digest[:16], "namespace": namespace, "labels": {
                  "app.kubernetes.io/instance": name, "app.kubernetes.io/component": "functions",
                  "app.kubernetes.io/managed-by": "supabase-manager"}}}
    items = [config]
    items.extend(_pair(namespace, name, "rest", rest_replicas, _rest(secret, pool)))
    items.extend(_pair(namespace, name, "functions", functions_replicas, _functions(secret, config)))
    return {"apiVersion": "v1", "kind": "List", "items": items}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    args = parser.add_subparsers(required=True).add_parser("render")
    for flag in ("namespace", "name", "secret"):
        args.add_argument("--" + flag, required=True)
    args.add_argument("--functions-dir")
    args.add_argument("--rest-replicas", type=int, default=1)
    args.add_argument("--functions-replicas", type=int, default=1)
    args.add_argument("--pool", type=int, default=8)
    try:
        manifest = render(**vars(parser.parse_args()))
    except (OSError, UnicodeError):
        parser.error("could not read local UTF-8 function files")
    except ValueError as exc:
        parser.error(str(exc))
    json.dump(manifest, sys.stdout, separators=(",", ":"))
    print()


if __name__ == "__main__":
    main()

"""Reuse loopback TLS for frequent K3s observations. Never cache API results."""
import base64
import http.client
import json
import os
from pathlib import Path
import re
import ssl
import subprocess
import threading
import time
from urllib.parse import quote

LOCAL = Path("/etc/rancher/k3s/k3s.yaml")
VIEW = Path("/run/credentials/sbi-view.service/view")
OWNER_QUERY = ("get", "configmap/sbi-compute-owner", "--ignore-not-found", "-o", "json")
OWNER_PATH = "/api/v1/namespaces/kube-system/configmaps/sbi-compute-owner"
KINDS = {
    "pods.metrics.k8s.io": ("/apis/metrics.k8s.io/v1beta1", "PodMetrics"),
    "nodes": ("/api/v1", "Node"),
    "pods": ("/api/v1", "Pod"),
    "services": ("/api/v1", "Service"),
    "replicasets": ("/apis/apps/v1", "ReplicaSet"),
    "deployments": ("/apis/apps/v1", "Deployment"),
    "horizontalpodautoscalers": ("/apis/autoscaling/v2", "HorizontalPodAutoscaler"),
    "endpointslices.discovery.k8s.io": ("/apis/discovery.k8s.io/v1", "EndpointSlice"),
}
NAME = re.compile("[a-z0-9][-a-z0-9.]*")


def routes(ns, args):
    if not args or args[0] != "get" or not NAME.fullmatch(ns):
        return
    if args == ("get", "namespace/kube-system", "-o", "json"):
        return [("/api/v1/namespaces/kube-system", None)]
    if len(args) == 3 and args[1] == "--raw":
        root = "/apis/metrics.k8s.io/v1beta1/"
        if args[2] == root+"nodes" or re.fullmatch(
                re.escape(root+"namespaces/"+ns+"/pods?labelSelector=")+r"[a-zA-Z0-9_.%-]+",args[2]):
            return [(args[2],None)]
        return
    if args[-2:] != ("-o","json") or len(args) not in (4,6):
        return
    query = ""
    if len(args) == 6:
        if args[2] != "-l":
            return
        query = "?labelSelector="+quote(args[3],safe="")
    paths = []
    for key in args[1].split(","):
        kind, sep, name = key.partition("/")
        if sep:
            if query or not NAME.fullmatch(name):
                return
            kind += "s"
        if kind not in KINDS:
            return
        root, item = KINDS[kind]
        if kind != "nodes":
            root += "/namespaces/"+ns
        paths.append((root+"/"+kind.split(".")[0]+sep+name+query, None if sep else item))
    if len(paths)>1 and not all(k for _,k in paths):
        return
    return paths


def connection(config):
    # Only the standard singleton K3s kubeconfig. Respect other contexts,
    # plugins, proxy settings and impersonation by leaving them to kubectl.
    try:
        import yaml
    except ModuleNotFoundError:
        if config != LOCAL:
            return
        # Offline K3s hosts may lack PyYAML. Decode the local file only on
        # connection setup, in a private pipe. Do not flatten external files.
        decoded = subprocess.run(["kubectl", "--kubeconfig", str(config), "config",
                                  "view", "--raw", "-o", "json"], timeout=3,
                                 stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                                 stdin=subprocess.DEVNULL, check=True)
        cfg = json.loads(decoded.stdout)
    else:
        cfg = yaml.safe_load(config.read_bytes())
    return configured_connection(config,cfg)


def configured_connection(config,cfg):
    ctx, = cfg["contexts"]
    cluster, = cfg["clusters"]
    user, = cfg["users"]
    c, u = cluster["cluster"], user["user"]
    if (cfg["current-context"] != ctx["name"] or
            ctx["context"] != {"cluster":cluster["name"],"user":user["name"]} or
            set(c) != {"server","certificate-authority-data"} or
            c["server"] != "https://127.0.0.1:6443" or
            set(u) != ({"token"} if config == VIEW else {"client-certificate-data","client-key-data"})):
        return
    tls = ssl.create_default_context(cadata=base64.b64decode(c["certificate-authority-data"]).decode())
    conn = http.client.HTTPSConnection("127.0.0.1",6443,timeout=3,context=tls)
    if config == VIEW:
        if not re.fullmatch(r"[A-Za-z0-9._-]+", u["token"]):
            return
        conn.view_auth = "Bearer "+u["token"]
        return conn
    with os.fdopen(os.memfd_create("sbi-k3s-client"),"wb") as f:
        for key in ("client-certificate-data","client-key-data"):
            f.write(base64.b64decode(u[key])+b"\n")
        f.flush()
        tls.load_cert_chain("/proc/self/fd/"+str(f.fileno()))
    return conn


def controller_routes(ns, project, args):
    """A fresh GET per guard. Never list secrets or widen named object reads."""
    if not args or args[0] != "get" or not NAME.fullmatch(ns) or not NAME.fullmatch(project):
        return
    if len(args) == 2 and args[1].startswith("--raw="):
        path = args[1][6:]
        if path == "/readyz" or re.fullmatch(
                r"/apis/coordination\.k8s\.io/v1/namespaces/kube-node-lease/leases/[a-z0-9][-a-z0-9.]*", path):
            return [(path, None)]
        return
    if args[-2:] != ("-o", "json") or len(args) < 4:
        return
    if args[1] in ("nodes", "pods"):
        return routes(ns, args)
    root = "/api/v1/namespaces/"
    paths = []
    for ref in args[1:-2]:
        kind, _, name = ref.partition("/")
        if not NAME.fullmatch(name):
            return
        if kind == "namespace" and name in ("kube-system", ns):
            path = root + name
        elif kind == "secret" and name in (project+"-controller", project+"-pg-keys", project+"-pg-stream"):
            path = root + ns + "/secrets/" + name
        elif kind in ("deployment", "service") and (name == project+"-pg" or name.startswith(project+"-pg-")):
            path = routes(ns, ("get", ref, "-o", "json"))[0][0]
        else:
            return
        paths.append((path, None))
    return paths


def reader_routes(ns, project, args, kwargs):
    """Only the read watcher observations. Unsupported options remain CLI calls."""
    if not NAME.fullmatch(ns) or not NAME.fullmatch(project) or not args or args[0] != "get":
        return
    if not kwargs:
        if args == ("get","--raw=/readyz","--request-timeout=4s"):
            return [("/readyz",None)]
        if args == ("get","namespace/kube-system","-o","json","--request-timeout=4s"):
            return routes(ns,args[:-1])
        if args == ("get","namespace/"+ns,"-o","json"):
            return [("/api/v1/namespaces/"+ns,None)]
        if args in (("get","nodes","-o","json"),("get","service/"+project+"-pg","-o","json")):
            return routes(ns,args)
        return
    if kwargs != {"timeout":4} or args[-2:] != ("-o","json"):
        return
    if args == ("get","deployment/"+project+"-read","-o","json"):
        return routes(ns,args)
    member = re.escape(project)+r"-ro-[1-5]"
    if len(args)==6 and args[1:3]==("pods","-l") and re.fullmatch(
            r"sbi-read in \("+member+r"(,"+member+r"){0,4}\)",args[3]):
        return routes(ns,args)
    if len(args) not in (6,8,10,12,14) or args[-3] != "--ignore-not-found":
        return
    paths=[]
    for dep,rs in zip(args[1:-3:2],args[2:-3:2]):
        if not re.fullmatch("deployment/"+member,dep) or not re.fullmatch(
                "replicaset/"+re.escape(dep.split("/")[1])+r"-[a-z0-9]+",rs):
            return
        for ref in (dep,rs):
            paths.extend(routes(ns,("get",ref,"-o","json")))
    return paths


def inventory_client(call, namespace, project):
    """Only for a single read-only observation on the registered local cluster."""
    target = getattr(call, "kube_target", None)
    if target != (LOCAL, namespace):
        return call
    return wrap(LOCAL, namespace, call, inventory=project)


def inventory_routes(ns, project, args, kwargs):
    if not NAME.fullmatch(ns) or not NAME.fullmatch(project) or not args or args[0] != "get":
        return
    if not kwargs:
        paths = controller_routes(ns, project, args)
        if paths:
            return paths
        if args == ("get", "--raw=/readyz/etcd"):
            return [("/readyz/etcd", None)]
    if kwargs not in ({}, {"timeout": 6}) or len(args) != 4 or args[-2:] != ("-o", "json"):
        return
    kind, _, name = args[1].partition("/")
    if not NAME.fullmatch(name):
        return
    if kind == "namespace" and name == "kube-system":
        return routes(ns, args)
    root = "/api/v1/namespaces/" + ns
    if kind == "secret" and name == project+"-api":
        return [(root+"/secrets/"+name, None)]
    if kind == "endpoints" and name == project+"-pg":
        return [(root+"/endpoints/"+name, None)]
    if kind == "configmap" and re.fullmatch(re.escape(project)+r"-(fn-[0-9a-f]{16}|pg-g[0-9]+-election)", name):
        return [(root+"/configmaps/"+name, None)]
    if ((kind == "deployment" and name in {project+"-"+role for role in ("auth","storage","functions","realtime","pg")})
            or (kind in ("replicaset","pod") and name.startswith(project+"-pg-"))):
        return routes(ns, args)


def wrap(config, namespace, cli, *, controller=None, reader=None, inventory=None):
    config = Path(config)
    if (controller is not None or reader is not None or inventory is not None) and config != LOCAL:
        return cli
    if config != VIEW and (config != LOCAL or not hasattr(os,"memfd_create")):
        return cli
    state = threading.local()

    def read(*args, **kwargs):
        if inventory is not None:
            paths = inventory_routes(namespace,inventory,args,kwargs)
        elif reader is not None:
            paths = reader_routes(namespace,reader,args,kwargs)
        elif controller is not None:
            paths = controller_routes(namespace, controller, args) if not kwargs else None
        elif namespace == "kube-system":
            # Only this exact owner read. Even --ignore-not-found must go
            # through kubectl on 404, since an empty result permits a create.
            if config != LOCAL or args != OWNER_QUERY or kwargs:
                return cli(*args,**kwargs)
            paths = [(OWNER_PATH,None)]
        else:
            paths = routes(namespace,args) if not kwargs or kwargs == {"timeout":5} else None
        if not paths:
            return cli(*args,**kwargs)
        deadline = time.monotonic()+4 if reader is not None else None
        if inventory is not None:
            deadline = time.monotonic()+kwargs.get("timeout",45)
        try:
            info = config.stat()
            identity = (info.st_ino, info.st_mtime_ns, info.st_size)
            if identity != getattr(state,"identity",None):
                if getattr(state,"conn",None):
                    state.conn.close()
                state.conn = connection(config)
                state.identity = identity
            if state.conn:
                items = []
                for path, kind in paths:
                    if deadline is not None:
                        remaining = deadline-time.monotonic()
                        if remaining<=0:
                            raise TimeoutError("reader inspection expired")
                        state.conn.timeout = min(3,remaining)
                        if state.conn.sock:
                            state.conn.sock.settimeout(state.conn.timeout)
                    headers = {"Accept":"application/json"}
                    if config == VIEW:
                        headers["Authorization"] = state.conn.view_auth
                    state.conn.request("GET",path,headers=headers)
                    response = state.conn.getresponse()
                    raw = response.read(8*1024*1024+1)
                    if deadline is not None and time.monotonic()>=deadline:
                        raise TimeoutError("reader inspection expired")
                    if response.status != 200 or len(raw)>8*1024*1024:
                        raise ValueError("read rejected")
                    if path == OWNER_PATH:
                        owner = json.loads(raw)
                        if (owner["kind"] != "ConfigMap" or owner["apiVersion"] != "v1"
                                or owner["metadata"]["namespace"] != "kube-system"
                                or owner["metadata"]["name"] != "sbi-compute-owner"):
                            raise ValueError("wrong owner binding")
                    if not kind and len(paths) == 1:
                        return raw
                    page = json.loads(raw)
                    if not kind:
                        if page["metadata"]["name"] != path.rsplit("/", 1)[1]:
                            raise ValueError("unexpected named object")
                        items.append(page)
                        continue
                    if page["kind"] != kind+"List" or page["metadata"].get("continue"):
                        raise ValueError("partial inventory")
                    for obj in page["items"]:
                        obj.setdefault("kind",kind)
                        obj.setdefault("apiVersion",page["apiVersion"])
                        items.append(obj)
                return json.dumps(dict(kind="List",apiVersion="v1",metadata={},items=items)).encode()
        except Exception:
            if getattr(state,"conn",None):
                state.conn.close()
            state.identity = None
        if deadline is not None:
            # A failed direct read must not grant the CLI another full timeout.
            remaining = deadline-time.monotonic()
            if remaining<=0:
                raise TimeoutError("reader inspection expired")
            kwargs["timeout"]=remaining
        return cli(*args,**kwargs)
    return read

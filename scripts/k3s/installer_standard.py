"""Standard two-data-node installation. No topology, workload or controller changes."""
import hmac
import os
from pathlib import Path
import re
import shlex
import socket
import stat
import time
from types import SimpleNamespace

from installer_host import (absent, bound_process, decode, digest, encode, file_sha, need, sha, trusted, wait_for)
import installer_units as units
from installer_units import (DATA, GUARD, MANAGER, SERVERS, SOCKET, process, proc_env, prop, system)
import checkpoint
import cluster_join
import manager_watch
import project_health
import project_starter
import project_worker
import standard_config
import standard_gateway
import standard_manager_install as manager
import v3_joint_assets
import v3_recovery
import v3_worker_limits

JOIN = Path("/etc/sbi/manager/join.env")
LOCAL = Path("/var/lib/sbi-project-join")
KUBE = Path("/etc/rancher/k3s/k3s.yaml")


def rpc(address, request):
    path = Path(address)
    info = path.lstat()
    need(path.resolve(strict=True)==path and stat.S_ISSOCK(info.st_mode) and not info.st_mode & 0o007,
         "unsafe project socket")
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(55)
        client.connect(str(path))
        client.sendall(encode(request)+b"\n")
        with client.makefile("rb") as stream:
            line = stream.readline(1<<20)
    need(line.endswith(b"\n") and os.path.samestat(info,path.lstat()), "project socket changed")
    result = decode(line)
    need(not result.get("error"), "project service rejected inspection")
    return result


def member_check(root, r, target, nodes):
    layout = r["identity"]
    state = r["database"]["failover"]
    need(root["evolution"]["phase"]=="complete" and r==root["evolution"]["ha"] and
         v3_recovery.bind(root)==v3_recovery.bind(r)==target["identity"] and
         layout.get("starterRole") in ("mixed","standby") and layout["witness"] is None and
         not root.get("pairedController") and not state.get("armed") and not state.get("generation") and
         not state.get("failures") and state["phase"]=="watch" and not r.get("migration") and
         r["database"]["replication"]["identity"]["system"]==target["system"],
         "unsupported takeover state or changed project identity")
    v3_recovery.registered_receivers(r)
    pins = [layout["db"],*layout["replicas"]]
    need(len(nodes)==len(pins)==2 and
         all(n["ready"] and n["control"] and
             any(all(n[k]==p[k] for k in ("name","ip","uid")) for p in pins) for n in nodes) and
         len({n["uid"] for n in nodes})==2, "expected exactly two registered Ready servers")


def health_check(health,writer):
    need(not health.get("blocked") and health["writer"]==writer and health["controller"]=="disabled" and
         health["quorum"]=="ready" and health["voters"]==2 and health["sync"]==health["expected"]==1 and
         health["gateway"] in ("absent","ready") and health["external"] in ("unknown","ready"),
         "quorum, writer, TLS replica, gateway or external probe conflict")


def validate_worker(raw, binding, target, policy):
    cfg = decode(raw)
    need(all(cfg[k]==v for k,v in binding.items()) and cfg["uid"]==target["functionsUID"] and
         cfg.get("api","").rstrip("/")==target["api"] and cfg.get("system",target["system"])==target["system"] and
         all(cfg.get(k) is True for k in ("v3View","readOnly","independentApps")), "wrong project Worker")
    if "budget" not in policy:
        need(set(policy)=={"unit","config"}, "unknown Worker configuration input")
        return cfg,{}
    need(set(policy)=={"unit","config","budget","gatewayFile","gatewaySHA256"} and
         file_sha(trusted(policy["gatewayFile"]))==policy["gatewaySHA256"],"gateway configuration changed")
    budget = policy["budget"]
    keys = ["parallelism","totalMs","idleMs"]
    need(set(budget)==set(keys) and all(type(budget[k]) is int for k in keys),
         "invalid Worker budget")
    value = ":".join([sha(raw),*(str(budget[k]) for k in keys)])
    return project_worker.upgrade_config(raw,value),dict(SBI_WORKER_BUDGET=value)


class Standard:
    def __init__(self,host):
        self.host = host
        t = self.target = host.target
        need(set(t)-{"repository","worker"}=={"identity","functionsUID","api","system","tenant","bucket"}
             and re.fullmatch(manager.ORIGIN,t["api"]) and re.fullmatch(units.ABS,str(host.kit))
             and re.fullmatch(units.ABS,host.cfg["masterFile"]) and absent(units.STAGE),
             "invalid standard target or unfinished unit override")
        self.env = units.parse_env(manager.ROOT/"manager.env")
        self.port = int(self.env["MANAGER_LISTEN_ADDR"].removeprefix("127.0.0.1:"))
        need(1024<=self.port<=65535 and self.env["MANAGER_LISTEN_ADDR"]=="127.0.0.1:"+str(self.port) and
             self.env["MANAGER_MODE"]=="cluster" and self.env["MANAGER_PROJECT_ONLY"]=="1" and
             self.env["MANAGER_DATABASE_PATH"]==str(DATA/"manager.db") and
             self.env["CLUSTER_PROJECT_BINDING_FILE"]==str(units.CREDENTIALS/"binding") and
             self.env["PROJECT_SERVERS_SOCKET"]==manager.CONTROL and "SBI_UPGRADE_GATE" not in self.env and
             "SBI_EXPECT_EXISTING_MANAGER" not in self.env and "SBI_STAGE_CREDENTIAL" not in self.env and
             not os.path.samefile(host.cfg["masterFile"],manager.ROOT/"master") and
             hmac.compare_digest(self.env["MASTER_ENCRYPTION_KEY"].encode(),host.master),
             "Manager environment is not a bound standard installation")
        directory = DATA.resolve(strict=True)
        need(directory in (DATA,Path("/var/lib/private")/DATA.name) and not directory.stat().st_mode & 0o077,
             "unknown Manager StateDirectory")
        self.db = directory/"manager.db"
        env = units.parse_env(JOIN)
        self.args = args = SimpleNamespace(kubeconfig=str(KUBE),**{
            k:env["SBI_JOIN_"+k.upper()] for k in ("cluster","namespace","namespace_uid","project","operation","server")})
        self.gid = int(env["SBI_MANAGER_GID"])
        self.project = "ha.k3s-"+args.operation
        self.query = dict(cluster=args.cluster,namespace=args.namespace,project=args.project,id=self.project)
        self.worker_binding = dict(project=self.project,application=args.project,namespace=args.namespace,cluster=args.cluster)
        self.services = {u:units.Unit(host,u,name) for u,name in (
            (MANAGER,"manager"), (SERVERS,"project_servers"),(GUARD,"project_node_guard"))}
        self.variables = {u:{} for u in self.services}
        self.worker = None
        self.view = None
        # Older native installations can set the existing socket in a
        # local drop-in. Never add a socket based on an upgrade profile.
        for item in shlex.split(prop(MANAGER,"Environment")):
            if item.startswith("CLUSTER_PROJECT_SOCKET_DIR="):
                key,value=item.split("=",1)
                need(self.env.setdefault(key,value)==value, "conflicting project sockets")
        if self.env.get("CLUSTER_PROJECT_SOCKET_DIR"):
            policy = t["worker"]
            unit = policy["unit"]
            need(re.fullmatch("[a-zA-Z0-9_-]+(@[a-zA-Z0-9_-]+)?[.]service",unit)
                 and unit not in self.services, "unsupported Worker unit")
            service = units.Unit(host,unit,"project_worker")
            folder = Path(self.env["CLUSTER_PROJECT_SOCKET_DIR"])
            self.worker_socket = folder/(self.project+".sock")
            self.worker_file = trusted(policy["config"])
            need(folder.is_absolute() and service.old.split()[4:]==[str(self.worker_file),str(folder)]
                 and not self.worker_file.stat().st_mode & 0o007, "unexpected Worker arguments or permissions")
            self.worker,self.variables[unit] = validate_worker(self.worker_file.read_bytes(),self.worker_binding,t,policy)
            need(not self.worker.get("backupSocket") or "repository" in t,
                 "pin the registered database backup repository")
            self.services[unit] = service
        else:
            need("worker" not in t,"cannot grant a new Worker to this installation")
            self.view = standard_config.policy(t["identity"],t["api"],t["functionsUID"],t["system"])
            self.variables[GUARD] = dict(SBI_STANDARD_VIEW=self.view)
        self.names = list(self.services)
        need(str(host.kit).startswith("/opt/") and all(p.stat().st_mode & 0o001 for p in [host.kit,*host.kit.parents])
             and all((u.target.stat().st_mode & 0o004) and all(d.stat().st_mode & 0o001 for d in u.target.parents)
                     for u in self.services.values()) and self.services[MANAGER].target.stat().st_mode & 0o001,
             "install the verified kit under a traversable, root-controlled /opt directory")
        self.base = self.original()
        need(host.journal.get("original",self.base)==self.base,
             "service files, cluster access or existing Worker settings changed")

    def original(self):
        paths = [JOIN,KUBE,*(manager.ROOT/k for k in ("manager.env","binding","token","master","provisioner"))]
        fingerprints = {str(p):file_sha(trusted(p,private=True)) for p in paths}
        for filename,key in (("master","MASTER_ENCRYPTION_KEY"),("provisioner","PROVISIONER_TOKEN")):
            need(hmac.compare_digest((manager.ROOT/filename).read_bytes(),self.env[key].encode()),
                 "Manager key source changed")
        if self.worker:
            fingerprints["worker"] = file_sha(trusted(self.worker_file))
            policy=self.target["worker"]
            if "budget" in policy:
                fingerprints["gateway"] = file_sha(trusted(policy["gatewayFile"]))
        fingerprints["socket"] = digest({str(p):file_sha(trusted(p)) for p in units.files(SOCKET)})
        return dict(files=digest(fingerprints),units={k:u.original() for k,u in self.services.items()})

    def settings(self, unit, pin):
        if unit==MANAGER:
            return dict(SBI_EXPECT_EXISTING_MANAGER="1",SBI_UPGRADE_GATE=pin)
        return self.variables[unit]

    def local_records(self):
        # A status RPC on old versions can expire a plan. Reject it before reading status.
        records = {}
        for path in (LOCAL/"join.json",LOCAL/"scaling.json"):
            if absent(path):
                continue
            st=path.lstat()
            need(path.resolve()==path and stat.S_ISREG(st.st_mode) and st.st_nlink==1 and
                 not st.st_mode & 0o077 and st.st_uid==LOCAL.stat().st_uid,"invalid local service state")
            data=decode(path.read_bytes())
            if path.name=="join.json":
                need(data["phase"] in ("idle","joined","drained") and not data.get("stopped"),
                     "pending or failed cluster operation")
            else:
                need(data["binding"]==dict(self.query,namespaceUID=self.args.namespace_uid) and
                     not data.get("preview"),"scaling plan or foreign cluster policy")
            records[path.name]=digest(data)
        if self.worker:
            jobs=Path(self.worker["state"])/(self.project+".json")
            if not absent(jobs):
                need(jobs.resolve()==jobs and jobs.is_file() and not any(j["status"]=="RUNNING"
                     for j in decode(jobs.read_bytes())), "pending project Worker job")
                records["worker"]=file_sha(jobs)
        return records

    def status(self, candidate):
        path=Path(manager.CONTROL)
        st=path.lstat()
        need(st.st_gid==self.gid and st.st_uid==process(SERVERS).stat().st_uid and
             stat.S_IMODE(st.st_mode)==0o660,"wrong service socket credentials")
        self.local_records()
        result=rpc(path,dict(self.query,request=dict(action="status")))
        state=result["starter"]
        need(result["cluster"]==self.args.cluster and result["busy"] is False and
             result["phase"] in ("idle","joined","drained") and state["phase"]=="awaiting-witness" and
             state["synchronous"] is True and state["automatic"] is False,
             "unexpected cluster state or management operation")
        if candidate:
            health_check(result["health"],state["primary"])
            if self.view:
                result=rpc(path,dict(self.query,request=dict(action="configurationView")))
                s=result["settings"]
                need(result["project"]==self.project and result["cluster"]==self.args.cluster and
                     s["revision"]==s["applied"] and s["values"]["configurationReadOnly"]=="true"
                     and s["secrets"]==[], "configuration view was not verified")
        if self.worker:
            for action in ("history","settings"):
                result=rpc(self.worker_socket,dict(self.worker_binding,action=action))
                need(result["project"]==self.project,"foreign project Worker")
                if action=="history":
                    need(not any(j["status"]=="RUNNING" for j in result["jobs"]), "pending backup")
                else:
                    s=result["settings"]
                    need(s["applied"]==s["revision"] and (not candidate or
                         (s["values"].get("workerLimitsEnabled")=="true")==self.can_edit_limits()),
                         "Worker settings not applied")

    def can_edit_limits(self):
        cfg=self.worker
        return bool(cfg and cfg.get("workerBudget") and cfg.get("functionWrite") is True and
                    cfg.get("runtimeWrite") is True and "functions" in cfg.get("runtimeRoles",["functions"]))

    def snapshot(self, candidate, running):
        need(self.original()==self.base, "original installation changed")
        pin = self.host.journal.get("pin","")
        return {k:u.check(candidate,self.settings(k,pin),k in running) for k,u in self.services.items()}

    def describe(self):
        candidate=not absent(self.services[MANAGER].path)
        return dict(source=self.base, candidate=candidate, services=self.snapshot(candidate,self.names),
                    records=self.local_records())

    def check(self,candidate,held):
        self.snapshot(candidate,self.names)
        proc=process(MANAGER)
        actual=proc_env(proc)
        need(self.env.items() <= actual.items() and
             actual.get("CLUSTER_PROJECT_SOCKET_DIR","")==self.env.get("CLUSTER_PROJECT_SOCKET_DIR",""),
             "running Manager environment differs")
        for name in ("binding","token"):
            # The projection may live only in the DynamicUser mount namespace.
            f=proc/"root"/units.CREDENTIALS.relative_to("/")/name
            need(not f.is_symlink() and f.is_file() and not f.stat().st_mode & 0o077 and
                 hmac.compare_digest(f.read_bytes(),(manager.ROOT/name).read_bytes()), "credential projection conflict")
        self.status(candidate)
        if not held:
            wait_for(lambda:manager.healthy(self.port),"Manager did not become ready")
        bound_process(self.db,int(proc.name))

    def runtime(self,report):
        need(report["binding"]==self.project and not report["projects"], "different Manager project")
        t=self.target
        call,nodes,_=cluster_join._cluster(self.args)
        path=project_starter._state(self.args)
        with checkpoint.runtime_reader(path):
            root=checkpoint.snapshot(path)
            r=v3_recovery.snapshot(path)
            member_check(root,r,t,nodes)
            health=project_health.sample(self.args,call,root)
            writer=r["database"]["failover"]["anchor"]["name"]
            health_check(health,writer)
            v3_recovery.verify_bound_writer(call,r)
            if "repository" in t:
                receipt=checkpoint.snapshot(trusted(t["repository"],directory=True)/"database-identity")
                need(receipt==dict(identity=t["identity"],system=t["system"],version=1),
                     "database recovery registration conflict")
            assets=v3_joint_assets.collect(call,r,manager.ROOT/"binding",t["tenant"],t["bucket"])
            b=assets["binding"]
            routes=standard_gateway.upstreams(call,r)
            need(b["api"]==t["api"] and b["site"]==r["identity"]["origin"] and
                 b["tokenFile"]==str(units.CREDENTIALS/"token") and
                 all(b[k+"IP"]==routes[k].split(":")[0] for k in ("auth","storage")) and
                 assets["versions"]["functions"]["uid"]==t["functionsUID"],"gateway or Worker identity changed")
            observed=manager_watch.probe(dict(host=t["api"][8:],identity=t["identity"],
                           publicKey=standard_gateway.legacy_keys(call,r)[0]),int(time.time()))
            need(observed["ok"],"public API health check failed")
            if self.view:
                snapshot=standard_config.read(call,r,self.view)
                revision=snapshot["revision"]
            else:
                p=standard_config.Reader(call,self.worker)
                deps,_,revision,applied=standard_config.settings.read(p)
                need(applied,"project settings not converged")
                if self.can_edit_limits():
                    c,_,_,_,values,_=v3_worker_limits.source(p,deps["functions"])
                    v3_worker_limits.arguments(c,self.worker,values or {"workerTimeoutMs":"60000"})
            need(root==checkpoint.snapshot(path),"project journal changed during inspection")
            return dict(project=self.project,system=t["system"],writer=writer,quorum=health["quorum"],
                        synchronous=1,automatic=False,api="ready",assets=digest(assets),
                        functionsSHA256=assets["functions"]["sha256"],
                        journal=digest(root),revision=revision,records=self.local_records(),
                        configuration="read-only" if self.view else "existing-worker",
                        workerLimits=self.can_edit_limits())

    def stop(self,reverse):
        self.snapshot(reverse,self.names)
        units.idle_guard()
        system("stop",MANAGER)
        self.status(reverse)
        self.snapshot(reverse,self.names[1:])

    def interrupted(self):
        need(self.original()==self.base,"original services changed")
        units.idle_guard()
        result={}
        for name,u in self.services.items():
            candidate=not absent(u.path)
            running=name!=GUARD and prop(name,"ActiveState")=="active"
            need(not running or name!=MANAGER, "Manager already running")
            invocation=u.check(candidate,self.settings(name,self.host.journal["pin"]),running,failed_ok=True)
            result[name]=[candidate,invocation]
        return result

    def suspend(self,evidence):
        for name in self.names:
            if name!=GUARD and (evidence[name][1] or prop(name,"ActiveState")=="failed"):
                system("stop",name)
        after=self.interrupted()
        need(all(after[k]==[v[0],None] for k,v in evidence.items()),"service changed during recovery")

    def restore(self,pin):
        for name,(candidate,running) in self.interrupted().items():
            need(not running,"service restarted")
            if candidate:
                u=self.services[name]
                units.remove(u.path,u.content(self.settings(name,pin)))
        system("daemon-reload")
        self.start(False)

    def stage(self,target,original):
        units.stage(self.host,target,original)
        self.snapshot(original is not None,self.names[1:])
        self.status(original is not None)
        units.idle_guard()
        for name in self.names[1:]:
            if name!=GUARD:
                system("stop",name)

    def frozen(self,reverse):
        units.idle_guard()
        self.snapshot(reverse,[])

    def activate(self,candidate,pin):
        self.frozen(not candidate)
        for name,u in self.services.items():
            content=u.content(self.settings(name,pin))
            if candidate:
                units.install(u.path,content)
            else:
                units.remove(u.path,content)
        system("daemon-reload")
        self.start(candidate)

    def start(self,candidate):
        self.snapshot(candidate,[])
        for name in self.names[1:]:
            if name!=GUARD:
                system("start",name)
        wait_for(lambda:Path(manager.CONTROL).is_socket() and
                 (not self.worker or self.worker_socket.is_socket()),"project services unavailable")
        self.status(candidate)
        system("start",MANAGER)

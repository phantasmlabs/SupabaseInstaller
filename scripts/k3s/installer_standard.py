"""Standard two-data-node installation. No topology, workload or controller changes."""
from contextlib import contextmanager
import copy
import hmac
import os
from pathlib import Path
import re
import shlex
import socket
import stat
import struct
import time
from types import SimpleNamespace

from installer_host import (Stop, absent, bound_process, decode, digest, encode, file_sha, need, sha, trusted, wait_for)
import installer_units as units
from installer_units import DATA, MANAGER, process, proc_env, prop, system
import installer_layout
import checkpoint
import cluster_join
import manager_watch
import project_health
import project_control
import project_starter
import project_worker
import standard_config
import standard_credentials
import standard_gateway
import standard_manager_install as manager
import v3_joint_assets
import v3_recovery
import v3_worker_limits

KUBE = Path("/etc/rancher/k3s/k3s.yaml")


def rpc(address, request, *, peer=None):
    path = Path(address)
    info = path.lstat()
    need(path.resolve(strict=True)==path and stat.S_ISSOCK(info.st_mode) and not info.st_mode & 0o007,
         "unsafe project socket")
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(55)
        client.connect(str(path))
        if peer is not None:
            creds=client.getsockopt(socket.SOL_SOCKET,socket.SO_PEERCRED,struct.calcsize("3i"))
            pid,uid,_=struct.unpack("3i",creds)
            need(pid==int(peer.name) and uid==info.st_uid==peer.stat().st_uid and
                 os.path.samestat(info,path.lstat()),"project socket not held by the registered service")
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
    witness = layout["witness"]
    armed = state.get("armed")
    need(root.get("installed") and r.get("installed") and root["identity"].get("single") and
         root["evolution"]["phase"]=="complete" and r==root["evolution"]["ha"] and
         v3_recovery.bind(root)==v3_recovery.bind(r)==target["identity"] and
         layout.get("starterRole") in ("mixed","standby") and
         root["identity"]["db"]==layout["db"] and (state["generation"] or state["anchor"]==layout["db"]) and
         not checkpoint.unresolved(root) and not root.get("migration") and
         type(state["generation"]) is int and state["generation"]>=0 and
         not any(state.get(k) for k in ("failures","suspected","retiring","external")) and
         state["phase"]=="watch" and not r.get("migration") and
         r["database"]["replication"]["identity"]["system"]==target["system"],
         "unsupported takeover state or changed project identity")
    if state["generation"]:
        import mixed_topology
        try:
            mixed_topology.writer(r)
        except (ValueError,KeyError,TypeError,IndexError):
            raise Stop("incomplete or conflicting election evidence") from None
    v3_recovery.registered_receivers(r)
    pins = [layout["db"],*layout["replicas"]]
    if witness is None:
        need(not root.get("pairedController") and not armed,"unexpected pair controller")
    else:
        need(layout["starterRole"]=="mixed" and root.get("pairedController") and armed and
             armed["system"]==target["system"] and set(armed["uids"])==set(armed["started"])==set(state["receiverNames"])
             and set(witness)=={"name","ip","uid"} and all(witness.values()),
             "missing paired controller or independent witness")
        pins.append(witness)
    need(len(nodes)==len(pins) and all(len({p[k] for p in pins})==len(pins) for k in ("name","ip","uid"))
         and all(n["ready"] and n["control"] and not n.get("cordoned") for n in nodes)
         and all(sum(all(n[k]==p[k] for k in ("name","ip","uid")) for n in nodes)==1 for p in pins),
         "expected exactly the registered Ready servers")


def health_check(health,writer,witness=False):
    need(not health.get("blocked") and health["writer"]==writer and
         health["controller"]==("recorded" if witness else "disabled") and
         all(type(health[k]) is int for k in ("voters","sync","expected")) and
         health["quorum"]=="ready" and health["voters"]==(3 if witness else 2) and
         health["sync"]==health["expected"]==1 and
         health["gateway"] in ("absent","ready") and health["external"] in ("unknown","ready"),
         "quorum, writer, TLS replica, gateway or external probe conflict")
    if witness:
        need(type(health.get("term")) is int and health["term"]>0 and health.get("holder") and
             type(health.get("heartbeat")) is int and -5<=time.time()-health["heartbeat"]<=60,
             "unconfirmed controller term or heartbeat")


def topology_pin(call,root,r,health,lease):
    """Pin all journal bytes except advancing WAL, plus both controller identities."""
    import runtime_topology
    witness = r["identity"]["witness"]
    health_check(health,r["database"]["failover"]["anchor"]["name"],witness is not None)
    if witness is None:
        need(lease.controller_pin() is None,"unexpected live controller")
        return digest(root)
    result = controller_check(call,root,r,lease,health=health)
    runtime_topology.observe(call,r)
    return result


def controller_check(call,root,r,lease,expected=None,*,health=None):
    import runtime_topology
    epoch = lease.controller_pin()
    need(epoch and re.fullmatch("[a-f0-9]{64}",epoch),"missing controller lease")
    observed = {}
    member = project_health.controller(call,root,r,observed)
    binding, _ = runtime_topology.controller_scope(member)
    need(health is None or all(observed[k]==health[k] for k in ("holder","term","controller")),
         "elected controller changed")
    need(lease.controller_pin()==epoch,"controller restarted")
    stable = copy.deepcopy(root)
    del runtime_topology.active(stable)["database"]["failover"]["armed"]["floor"]
    result = digest([stable,epoch,binding])
    need(expected is None or result==expected,"controller identity or journal changed")
    return result


def stable_snapshot(previous,current):
    import runtime_topology
    return (runtime_topology.same_observation(previous,current)
            if previous.get("pairedController") else previous==current)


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


class ManagerUnavailable(Stop):
    """Only an exhausted readiness probe, never an identity or lease check."""


class Standard:
    def __init__(self,host,*,inventory_kit=None):
        self.host = host
        t = self.target = host.target
        need(set(t)-{"repository","worker"}=={"identity","functionsUID","api","system","tenant","bucket"}
             and re.fullmatch(manager.ORIGIN,t["api"]) and re.fullmatch(units.ABS,str(host.kit))
             and re.fullmatch(units.ABS,host.cfg["masterFile"]) and absent(units.STAGE),
             "invalid standard target or unfinished unit override")
        self.env = units.parse_env(manager.ROOT/"manager.env")
        binding=decode(trusted(manager.ROOT/"binding",private=True).read_bytes())
        self.layout = layout = installer_layout.resolve(self.env["PROJECT_SERVERS_SOCKET"],binding,t["identity"],t["api"])
        self.port = int(self.env["MANAGER_LISTEN_ADDR"].removeprefix("127.0.0.1:"))
        need(1024<=self.port<=65535 and self.env["MANAGER_LISTEN_ADDR"]=="127.0.0.1:"+str(self.port) and
             self.env["MANAGER_MODE"]=="cluster" and self.env["MANAGER_PROJECT_ONLY"]=="1" and
             self.env["MANAGER_DATABASE_PATH"]==str(DATA/"manager.db") and
             self.env["CLUSTER_PROJECT_BINDING_FILE"]==str(units.CREDENTIALS/"binding") and
             "SBI_UPGRADE_GATE" not in self.env and "SBI_PROJECT_CONTROL" not in self.env and
             "SBI_EXPECT_EXISTING_MANAGER" not in self.env and "SBI_STAGE_CREDENTIAL" not in self.env and
             not os.path.samefile(host.cfg["masterFile"],manager.ROOT/"master") and
             hmac.compare_digest(self.env["MASTER_ENCRYPTION_KEY"].encode(),host.master),
             "Manager environment is not a bound standard installation")
        directory = DATA.resolve(strict=True)
        need(directory in (DATA,Path("/var/lib/private")/DATA.name) and not directory.stat().st_mode & 0o077,
             "unknown Manager StateDirectory")
        self.db = directory/"manager.db"
        self.join_env = env = units.parse_env(layout.join)
        layout.verify_join(env,t["identity"])
        self.args = args = SimpleNamespace(kubeconfig=str(KUBE),starter_state=layout.starter,**{
            k:env["SBI_JOIN_"+k.upper()] for k in ("cluster","namespace","namespace_uid","project","operation","server")})
        self.gid = int(env["SBI_MANAGER_GID"])
        self.project = "ha.k3s-"+args.operation
        self.query = dict(cluster=args.cluster,namespace=args.namespace,project=args.project,id=self.project)
        self.worker_binding = dict(project=self.project,application=args.project,namespace=args.namespace,cluster=args.cluster)
        self.services = {u:units.Unit(host,u,name,layout) for u,name in (
            (MANAGER,"manager"), (layout.servers,"project_servers"),(layout.guard,"project_node_guard"))}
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
            need(not layout.root, "independent service with an additional Worker requires review")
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
            self.variables[layout.guard] = dict(SBI_STANDARD_VIEW=self.view)
        self.names = list(self.services)
        self.inventory_kit = inventory_kit
        self.control = None
        if inventory_kit is not None:
            need(self.view and not self.worker and re.fullmatch(units.ABS,str(inventory_kit))
                 and str(inventory_kit).startswith("/opt/"), "conflicting Worker or invalid inventory kit")
            unit = self.services[MANAGER]
            unit.target = trusted(inventory_kit/"bin/manager")
            unit.new,_ = units.replace_command(unit.old,"manager",unit.target,layout)
        need(str(host.kit).startswith("/opt/") and all(p.stat().st_mode & 0o001 for p in [host.kit,*host.kit.parents])
             and all((u.target.stat().st_mode & 0o004) and all(d.stat().st_mode & 0o001 for d in u.target.parents)
                     for u in self.services.values()) and self.services[MANAGER].target.stat().st_mode & 0o001,
             "install the verified kit under a traversable, root-controlled /opt directory")
        self.base = self.original()
        need(host.journal.get("original",self.base)==self.base,
             "service files, cluster access or existing Worker settings changed")

    def bind_control(self):
        """Only a signed handoff can move the independently installed service pair."""
        need(self.layout.root and self.inventory_kit and self.view and not self.worker and not self.control,
             "expected a dedicated project control release")
        directory = self.inventory_kit/"scripts/k3s"
        for path in [self.inventory_kit/"SHA256SUMS",*(directory/(k+".py") for k in project_control.MODULES)]:
            need(trusted(path).stat().st_mode & 0o004,"project services cannot read control release inputs")
        self.control = project_control.descriptor(directory)
        for name in (self.layout.servers,self.layout.guard):
            unit = self.services[name]
            unit.target = trusted(directory/(unit.name+".py"))
            need(unit.target.stat().st_mode & 0o004 and
                 all(d.stat().st_mode & 0o001 for d in unit.target.parents),
                 "project service cannot read the verified kit")
            unit.new,_ = units.replace_command(unit.old,unit.name,unit.target,self.layout)
            self.variables[name]["SBI_PROJECT_CONTROL"] = self.control["release"]

    def original(self):
        layout=self.layout
        paths = [layout.join,KUBE,*(manager.ROOT/k for k in ("manager.env","binding","token","master","provisioner"))]
        sockets=units.files(layout.socket)
        if layout.root:
            need(units.parse_env(layout.join)==self.join_env, "dedicated project registration changed")
            layout.verify_join(self.join_env,self.target["identity"])
            paths.append(layout.root/"binding.json")
            layout.check_unit(layout.socket,sockets,[trusted(p).read_text() for p in sockets])
            layout.check_guard_socket()
            need(prop(layout.socket,"ActiveState")=="active" and prop(layout.socket,"NeedDaemonReload")=="no" and
                 prop(layout.socket,"Listen")==str(layout.guard_path)+" (Stream)" and
                 prop(MANAGER,"SupplementaryGroups").split()==[layout.group],
                 "dedicated guard or Manager group changed")
        fingerprints = {str(p):file_sha(trusted(p,private=True)) for p in paths}
        for filename,key in (("master","MASTER_ENCRYPTION_KEY"),("provisioner","PROVISIONER_TOKEN")):
            need(hmac.compare_digest((manager.ROOT/filename).read_bytes(),self.env[key].encode()),
                 "Manager key source changed")
        if self.worker:
            fingerprints["worker"] = file_sha(trusted(self.worker_file))
            policy=self.target["worker"]
            if "budget" in policy:
                fingerprints["gateway"] = file_sha(trusted(policy["gatewayFile"]))
        fingerprints["socket"] = digest({str(p):file_sha(trusted(p)) for p in sockets})
        return dict(files=digest(fingerprints),units={k:u.original() for k,u in self.services.items()})

    def settings(self, unit, pin):
        if unit==MANAGER:
            values = dict(SBI_EXPECT_EXISTING_MANAGER="1",SBI_UPGRADE_GATE=pin)
            if self.inventory_kit is not None:
                values["SBI_PROJECT_INVENTORY"] = self.args.operation
            if self.control:
                values["SBI_PROJECT_CONTROL"] = self.control["release"]
            return values
        return self.variables[unit]

    def local_records(self):
        # A status RPC on old versions can expire a plan. Reject it before reading status.
        records = {}
        local=self.layout.local
        need(local.resolve(strict=True)==local and local.is_dir() and not local.stat().st_mode & 0o077,
             "invalid project service state directory")
        for path in (local/"join.json",local/"scaling.json"):
            if absent(path):
                continue
            st=path.lstat()
            need(path.resolve()==path and stat.S_ISREG(st.st_mode) and st.st_nlink==1 and
                 not st.st_mode & 0o077 and st.st_uid==local.stat().st_uid,"invalid local service state")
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
        path=self.layout.control
        server=process(self.layout.servers)
        st=path.lstat()
        need(st.st_gid==self.gid and st.st_uid==server.stat().st_uid==self.layout.local.stat().st_uid and
             stat.S_IMODE(st.st_mode)==0o660,"wrong service socket credentials")
        need(self.join_env.items() <= proc_env(server).items(),"running project service registration differs")
        self.local_records()
        if self.layout.root:
            before=units.before_inspection(self.layout,server)
        result=rpc(path,dict(self.query,request=dict(action="status")),peer=server)
        if self.control:
            need(result.get("control")==self.control and type(result["control"]["protocol"]) is int,
                 "project server and node guard did not attest the selected release")
        state=result["starter"]
        witness = state.get("witness")
        protected = witness is not None
        if protected:
            import mixed_topology
            live = checkpoint.snapshot(project_starter._state(self.args))["evolution"]["ha"]
            layout=live["identity"]
            term=mixed_topology.writer(live)
            need(witness==layout["witness"]["name"] and state["primary"]==term["anchor"]["name"]
                 and state.get("standby")==term["followers"][0]["name"] and len({state["primary"],state["standby"],witness})==3
                 and state["phase"]=="protected" and state["automatic"] is True,
                 "unconfirmed protected starter")
            health_check(result["health"],state["primary"],True)
        need(result["cluster"]==self.args.cluster and result["busy"] is False and
             result["phase"] in ("idle","joined","drained") and (protected or state["phase"]=="awaiting-witness") and
             state["synchronous"] is True and state["automatic"] is protected,
             "unexpected cluster state or management operation")
        if self.layout.root:
            # inventory, starterStatus, lifecycleStatus and (newer servers) healthStatus
            need("runtimeState" in result,"missing lifecycle inspection")
            units.finish_inspection(self.layout,server,before,3+int("health" in result))
        if candidate:
            health_check(result["health"],state["primary"],protected)
            if self.view:
                if self.layout.root:
                    before=units.before_inspection(self.layout,server)
                result=rpc(path,dict(self.query,request=dict(action="configurationView")),peer=server)
                s=result["settings"]
                need(result["project"]==self.project and result["cluster"]==self.args.cluster and
                     s["revision"]==s["applied"] and s["values"]["configurationReadOnly"]=="true"
                     and s["secrets"]==[], "configuration view was not verified")
                if self.layout.root:
                    units.finish_inspection(self.layout,server,before,2)  # inventory and configurationView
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
        if self.layout.root:
            groups,=re.findall(r"(?m)^Groups:(.*)$",(proc/"status").read_text())
            need(str(self.gid) in groups.split(),"Manager cannot access its dedicated project group")
            units.idle_guard(self.layout)
        for name in ("binding","token"):
            # The projection may live only in the DynamicUser mount namespace.
            expected=trusted(manager.ROOT/name,private=True).read_bytes()
            need(standard_credentials.matches(name,expected,proc=proc), "credential projection conflict")
        self.status(candidate)
        if not held:
            try:
                wait_for(lambda:manager.healthy(self.port),"Manager did not become ready")
            except Stop as error:
                bound_process(self.db,int(proc.name))
                raise ManagerUnavailable(str(error)) from error
        bound_process(self.db,int(proc.name))

    @contextmanager
    def topology(self,report):
        need(report["binding"]==self.project and not report["projects"], "different Manager catalog binding")
        call,nodes,_=cluster_join._cluster(self.args)
        path=project_starter._state(self.args)
        with checkpoint.runtime_preview(path) as lease:
            root=checkpoint.snapshot(path)
            r=root["evolution"]["ha"]
            member_check(root,r,self.target,nodes)
            if r["database"]["failover"]["generation"]:
                import mixed_topology
                mixed_topology.election(call,r)
            health=project_health.sample(self.args,call,root)
            health["journalPin"]=topology_pin(call,root,r,health,lease)
            yield call,root,r,health
            if root.get("pairedController"):
                controller_check(call,root,r,lease,health["journalPin"])
            need(stable_snapshot(root,checkpoint.snapshot(path)),"project journal changed during inspection")

    def audit(self):
        """Service discovery only. No approval, registration, or recovery attestation."""
        need(not self.host.journal and self.host.cfg["recovery"]=={}, "use a separate initial audit profile")
        self.check(False,held=False)
        before=self.describe()
        report=self.host.inspect(self.db,self.env,64)
        with self.topology(report) as (_,_,_,health):
            result=dict(authorized=False,databaseVerified=False,recoveryVerified=False,services=self.names,
                        servicesSHA256=digest(before),control=str(self.layout.control),project=self.args.project,
                        quorum=health["quorum"],synchronous=health["sync"],automatic=health["voters"]==3,schema=64)
        need(before==self.describe(),"project service changed during audit")
        return result

    def runtime(self,report):
        t=self.target
        with self.topology(report) as (call,root,r,health):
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
            return dict(project=self.project,system=t["system"],writer=health["writer"],quorum=health["quorum"],
                        synchronous=1,automatic=health["voters"]==3,api="ready",assets=digest(assets),
                        functionsSHA256=assets["functions"]["sha256"],
                        journal=health["journalPin"],revision=revision,records=self.local_records(),
                        configuration="read-only" if self.view else "existing-worker",
                        workerLimits=self.can_edit_limits())

    def stop(self,reverse):
        self.snapshot(reverse,self.names)
        if self.layout.root:
            self.status(reverse)
            need(digest(self.describe())==self.host.journal["review"]["servicesSHA256"],
                 "service or project operation changed during final inspection")
        units.idle_guard(self.layout)
        system("stop",MANAGER)
        self.status(reverse)
        self.snapshot(reverse,self.names[1:])

    def interrupted(self):
        need(self.original()==self.base,"original services changed")
        units.idle_guard(self.layout)
        result={}
        for name,u in self.services.items():
            candidate=not absent(u.path)
            running=name!=self.layout.guard and prop(name,"ActiveState")=="active"
            need(not running or name!=MANAGER, "Manager already running")
            invocation=u.check(candidate,self.settings(name,self.host.journal["pin"]),running,failed_ok=True)
            result[name]=[candidate,invocation]
        return result

    def suspend(self,evidence):
        for name in self.names:
            if name!=self.layout.guard and (evidence[name][1] or prop(name,"ActiveState")=="failed"):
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
        units.idle_guard(self.layout)
        for name in self.names[1:]:
            if name!=self.layout.guard:
                system("stop",name)

    def frozen(self,reverse):
        units.idle_guard(self.layout)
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
            if name!=self.layout.guard:
                system("start",name)
        wait_for(lambda:self.layout.control.is_socket() and
                 (not self.worker or self.worker_socket.is_socket()),"project services unavailable")
        self.status(candidate)
        system("start",MANAGER)


def pair_origin(root):
    """Reconstruct only the inverse of starter_evolve.start + first arm."""
    previous = copy.deepcopy(root)
    need(previous.pop("pairedController",None),"missing controller binding")
    r = previous["evolution"]["ha"]
    need(r["identity"]["witness"] and r["identity"]["starterRole"]=="mixed","not a witnessed mixed pair")
    r["identity"]["witness"] = None
    state = r["database"]["failover"]
    need(state.pop("armed",None) and state.pop("failures",None)==0 and state["generation"]==0
         and state["phase"]=="watch","not the original armed writer")
    return digest(previous)

"""Upgrade only the two local Installer services. Never run Compose in a tenant project."""
import hmac
import os
from pathlib import Path
import re
import shutil
import stat
import time

from installer_source import Inputs, LABEL, NAMES
import installer_preserve as preserve
from installer_recovery import stamp as timestamp
from installer_host import (absent, bound_process, command, decode, digest, encode, file_sha, need,
                            publish, trusted, unique, wait_for)

DATA = "/var/lib/supabase-manager"
SOCKET = "unix:///var/run/docker.sock"
BIN = "/usr/local/bin/"


def docker(*args, data=b"", env=None, cwd="/", timeout=100):
    # Pin the native host socket, never Docker contexts, remote nodes or a rootless proxy.
    return command(["docker", "--host", SOCKET, *args], "local Docker "+args[0],
                   cwd=cwd, env=env, data=data, timeout=timeout)


def environment(container):
    return unique([pair.split("=", 1) for pair in container["Config"]["Env"]])


def containers(project):
    ids = docker("ps", "-aq", "--no-trunc", "--filter", "label="+LABEL+"project="+project).decode().split()
    need(ids and all(re.fullmatch("[0-9a-f]{64}", v) for v in ids), "missing Docker project")
    found = {}
    for c in decode(docker("container", "inspect", *ids)):
        labels = c["Config"]["Labels"]
        name = labels[LABEL+"service"]
        need(c["Id"] in ids and labels[LABEL+"project"] == project and name not in found and
             labels.get(LABEL+"oneoff", "").lower() == "false", "unexpected or duplicate service")
        found[name] = c
    return found


def ordered_mounts(c):
    """Docker may enumerate the same mount map in a different order on each inspect."""
    mounts=c["Mounts"]
    need(isinstance(mounts,list) and all(isinstance(m,dict) and isinstance(m.get("Destination"),str)
         and m["Destination"].startswith("/") and ".." not in Path(m["Destination"]).parts
         and str(Path(m["Destination"]))==m["Destination"] for m in mounts) and
         len({m["Destination"] for m in mounts})==len(mounts), "ambiguous Docker mount destination")
    # Preserve every field, including propagation, mode, RW and source.
    return sorted(mounts,key=lambda m:m["Destination"])


def mount(c, dest):
    items = [m for m in c["Mounts"] if m["Destination"] == dest]
    need(len(items) == 1, "missing or ambiguous mount")
    return items[0]


def healthy(c):
    state = c["State"]
    return (state["Status"] == "running" and not state["Paused"] and
            state.get("Health", {}).get("Status", "healthy") == "healthy")


def check_workloads(req, current, now):
    # project_services.status was not refreshed on several older installations.
    # Require the whole configured service set and fresh Docker successes. A
    # database password/identity query is additionally required by runtime().
    slug = req["slug"]
    flags = req["services"]
    choices = {"database":("db",), "postgresMeta":("meta",), "gateway":("api-gw","kong","envoy"),
               "logs":("analytics","logflare")}
    for flag in ("auth","rest","realtime","storage","functions","supavisor","studio","vector","imgproxy"):
        choices[flag]=(flag,)
    need(set(flags)==set(choices)|{"directDb"} and all(type(v) is bool for v in flags.values())
         and flags["database"], "invalid project service flags")
    expected=set()
    for flag,options in choices.items():
        found=set(options)&set(current)
        need(len(found)==int(flags[flag]), "configured project service mismatch: "+slug+"/"+flag)
        expected.update(found)
    if flags["auth"]:
        expected.add("auth-templates")
    if flags["functions"]:
        expected.add("function-log-collector")
        if "deno-cache" in current:
            expected.add("deno-cache")
    if flags["supavisor"] and "db-config" in current:
        expected.add("db-config")
    need(set(current)==expected, "missing or extra project containers: "+slug)
    cold=req["status"]=="STOPPED"
    need((cold and req["health"]=="STOPPED") or (req["status"]=="RUNNING" and
         req["health"] in ("HEALTHY","UNHEALTHY","UNKNOWN","DEGRADED")), "ambiguous project state: "+slug)
    observed={}
    for name,c in current.items():
        st=c["State"]
        need(not any(st.get(k) for k in ("Paused","Restarting","Dead","Error","OOMKilled")),
             "unsettled project service: "+slug+"/"+name)
        if cold:
            need(st["Status"]=="exited" and not st["Running"] and st["Pid"]==0 and
                 (name!="db" or st["ExitCode"]==0), "stopped project service changed: "+slug+"/"+name)
        else:
            need(st["Running"] and st["Pid"]>0 and healthy(c), "unhealthy project service: "+slug+"/"+name)
            if name=="auth-templates" and not c["Config"].get("Healthcheck"):
                need(not st.get("Health"),"unexpected helper health state")
            else:
                health=st.get("Health") or {}
                log=health.get("Log") or []
                need(health.get("Status")=="healthy" and health.get("FailingStreak")==0 and
                     log and log[-1]["ExitCode"]==0, "missing successful probe: "+slug+"/"+name)
                last=timestamp(log[-1]["End"])
                cfg=c["Config"]["Healthcheck"]
                window=max(60,3*((cfg.get("Interval") or 30_000_000_000)+
                                 (cfg.get("Timeout") or 30_000_000_000))/1e9)
                need(0<=now-last<=min(window,600) and last>=timestamp(st["StartedAt"]) and
                     (req["health"]=="HEALTHY" or last>timestamp(req["updatedAt"])),
                     "stale service health evidence: "+slug+"/"+name)
        observed[name]=[c["Id"],c["Image"],st["StartedAt"],st["FinishedAt"],st["ExitCode"],
                        c["RestartCount"],ordered_mounts(c),c["Config"]["Labels"].get(LABEL+"config-hash")]
    return digest(observed)


def cold_capacity(root, slug, container):
    # Space for an isolated writable copy. Do not estimate from compressed
    # archive bytes or follow links into other project trees.
    data=Path(root)/slug/"volumes/db/data"
    need(data.is_absolute() and data.resolve(strict=True)==data and data.is_dir() and
         mount(container,"/var/lib/postgresql/data")["Source"]==str(data),
         "unrecognized stopped data directory")
    engine=Path(docker("info","--format","{{.DockerRootDir}}").decode().strip())
    need(engine.is_absolute() and engine.resolve(strict=True)==engine and engine.is_dir(),
         "cannot identify local Docker storage")
    size=0
    stack=[data]
    while stack:
        with os.scandir(stack.pop()) as entries:
            for entry in entries:
                st=entry.stat(follow_symlinks=False)
                if stat.S_ISDIR(st.st_mode):
                    stack.append(entry.path)
                else:
                    need(stat.S_ISREG(st.st_mode) and st.st_nlink==1,"unsupported cold data file")
                    size+=st.st_size
    need(size>0 and shutil.disk_usage(engine).free>=2*size+(256<<20),
         "insufficient local space to verify a stopped database")


def overlay(kit, pin, policy=""):
    services = {}
    for name in NAMES:
        env = (dict(SBI_EXPECT_EXISTING_MANAGER="1", SBI_UPGRADE_GATE=pin)
               if name == "manager" else dict(SBI_PRESERVE_PROJECTS="1"))
        if policy:
            env["SBI_PRESERVED_STOPPED"]=policy
        services[name] = dict(environment=env, volumes=[dict(type="bind", source=str(kit/"bin"/name),
            target=BIN+name, read_only=True, bind=dict(create_host_path=False))])
    return {"services": services}


def fingerprint(c, name, kit, pin, policy=""):
    """The only permitted changes to an existing container are the kit binary and switches."""
    config = c["Config"]
    env = environment(c)
    mounts = [m for m in ordered_mounts(c) if m["Destination"] != BIN+name]
    expected = overlay(kit, pin, policy)["services"][name]["environment"]
    if pin:
        m = mount(c, BIN+name)
        need(m["Source"] == str(kit/"bin"/name) and m["Type"] == "bind" and not m["RW"]
             and all(env.get(k) == v for k, v in expected.items()), "wrong binary or upgrade switches")
        for k in expected:
            del env[k]
    else:
        need(len(mounts) == len(c["Mounts"]) and "SBI_PRESERVED_STOPPED" not in env and not env.get("SBI_UPGRADE_GATE") and
             not env.get("SBI_PRESERVE_PROJECTS") and env.get("SBI_EXPECT_EXISTING_MANAGER","0") == "0",
             "unexpected existing override")
        env.pop("SBI_EXPECT_EXISTING_MANAGER", None)
    hc = c["HostConfig"]
    need(not hc["Privileged"] and hc["ReadonlyRootfs"] and config["Entrypoint"] == [BIN+name] and
         not config["Cmd"] and config["User"] in (("manager","10001") if name == "manager" else ("","root","0")),
         "unexpected Installer entrypoint or privileges")
    controls = {k:hc[k] for k in ("Privileged","ReadonlyRootfs","CapAdd","CapDrop","SecurityOpt",
                "RestartPolicy","NetworkMode","ExtraHosts","PortBindings","Tmpfs")}
    return digest([env, config["User"], c["Image"], config["Healthcheck"], controls,
                   mounts, sorted(c["NetworkSettings"]["Networks"])])


class Compose:
    names = list(NAMES)

    def __init__(self, host, *, audit=False):
        self.host = host
        t = host.target
        self.project = t["project"]
        self.policy=preserve.policy(t) if not audit else ""
        need(re.fullmatch("[a-z0-9][a-z0-9_-]*", self.project), "invalid Installer project")
        if not audit:
            need(set(t)-{"preserveStopped","replay"}=={"project","projects"} and t["projects"] and
                 not any(self.project=="supabase-manager-"+s for s in set(t["projects"])|set(t.get("preserveStopped",{}))),
                 "invalid local target")
        current = self.current()
        self.override = None if audit else host.state/"installer.compose.json"
        self.inputs = Inputs(current, host.journal.get("original"), t.get("replay"))
        self.base = self.inputs.base
        need(self.override not in self.inputs.files and re.fullmatch(r"[/A-Za-z0-9_.-]+", str(host.kit)),
             "invalid Compose paths")
        self.env = environment(current["manager"])
        provisioner = environment(current["provisioner"])
        self.root = provisioner["PROJECT_ROOT"]
        need(self.env["MANAGER_DATABASE_PATH"] == DATA+"/manager.db" and
             self.env.get("PROVISIONER_URL") == "http://provisioner:9090" and
             hmac.compare_digest(self.env["PROVISIONER_TOKEN"], provisioner["MANAGER_TOKEN"]) and
             provisioner.get("DOCKER_HOST") == SOCKET and not provisioner.get("PROVISIONER_MODE") and
             not provisioner.get("DOCKER_CONTEXT") and self.env.get("MANAGER_MODE","standalone")=="standalone",
             "different management backend or token")
        for path in ("/var/run/docker.sock", self.root):
            m = mount(current["provisioner"],path)
            need(m["Type"] == "bind" and m["Source"] == path and m["RW"], "unexpected provisioner mount")
        data = mount(current["manager"],DATA)
        need(data["Type"] == "volume" and data["RW"] and data["Driver"] == "local" and
             data["Name"] == self.project+"_manager-data", "wrong Manager volume")
        info, = decode(docker("volume","inspect",data["Name"]))
        need(info["Mountpoint"] == data["Source"] and not info.get("Options") and
             info["Labels"][LABEL+"project"] == self.project and info["Labels"][LABEL+"volume"] == "manager-data",
             "volume not owned by this installation")
        self.volume = data["Name"]
        self.db = Path(data["Source"])/"manager.db"
        self.initial = {name:c["Id"] for name,c in current.items()}
        self.config = self.source()
        self.pins = self.base.get("containers") or {
            name:fingerprint(current[name],name,host.kit,None) for name in NAMES}
        if self.policy:
            need(not self.env.get("MANAGER_BACKUP_SCHEDULE") and not provisioner.get("DATABASE_BACKUP_ROOT"),
                 "preservation requires an installation without scheduled database or WAL workers")
            self.env["SBI_PRESERVED_STOPPED"]=self.policy
        need(self.config == self.base.get("config", self.config), "original Compose files or images changed")

    def current(self):
        values = containers(self.project)
        need(set(values) == set(NAMES), "unknown Installer Compose service")
        return values

    def compose(self, candidate, *args):
        cmd,env = self.inputs.arguments(self.project,self.override if candidate else None)
        return docker(*cmd,*args,cwd=self.inputs.cwd,env=env,timeout=150)

    def source(self):
        rendered = decode(self.compose(False,"config","--format","json"))
        need(set(rendered["services"]) == set(NAMES) and rendered["name"] == self.project,
             "unsupported Installer stack")
        images = {}
        for name,service in rendered["services"].items():
            need(not service.get("profiles") and service["image"] == "supabase-"+name+":"+self.inputs.tag,
                 "unexpected Installer image")
            image, = decode(docker("image","inspect",service["image"]))
            images[name] = image["Id"]
        return dict(render=digest(rendered), images=images, inputs=self.inputs.snapshot())

    def original(self):
        return dict(self.base, config=self.config, containers=self.pins)

    def validate(self, current, candidate):
        need(self.source() == self.config, "Installer source configuration changed")
        pin = self.host.journal["pin"] if candidate else None
        if candidate:
            need(trusted(self.override,private=True).read_bytes() == encode(overlay(self.host.kit,pin,self.policy)),
                 "Installer override changed")
        hashes = unique([line.split() for line in self.compose(candidate,"config","--hash=*").decode().splitlines()])
        for name,c in current.items():
            labels = c["Config"]["Labels"]
            need(labels[LABEL+"config-hash"] == hashes[name],
                 "original Compose settings did not reproduce the "+name+" configuration hash")
            need(self.inputs.labels_match(labels,self.override if candidate else None,
                                          self.host.journal.get("phase","").startswith(("rollback-","rolled-back","recovering"))) and
                 c["Config"]["Image"] == "supabase-"+name+":"+self.inputs.tag and
                 c["Image"] == self.config["images"][name] and
                 fingerprint(c,name,self.host.kit,pin,self.policy) == self.pins[name],
                 "Installer services differ from reviewed Compose definition")

    def describe(self):
        current = self.current()
        candidate = bool(environment(current["manager"]).get("SBI_UPGRADE_GATE"))
        self.validate(current,candidate)
        return dict(source=self.original(), candidate=candidate, services={
            k:[c["Id"],c["State"]["StartedAt"]] for k,c in current.items()})

    def check(self, candidate, held):
        def ready():
            current = self.current()
            self.validate(current,candidate)
            need(all(c["State"]["Status"] == "running" for c in current.values()), "service not running")
            return all(healthy(c) or (name == "manager" and held) for name,c in current.items())
        wait_for(ready, "Installer health check failed")
        manager=self.current()["manager"]
        bound_process(self.db,manager["State"]["Pid"])
        if not held:
            docker("exec",manager["Id"],"wget","-q","--spider",
                   "http://127.0.0.1:8080/health/ready",timeout=12)

    def runtime(self, report, *, capture=None):
        expected = self.host.target["projects"]
        held=self.host.target.get("preserveStopped",{})
        projects = {p["slug"]:p for p in report["projects"]}
        need(len(projects) == len(report["projects"]) and set(expected)|set(held) == set(projects) and
             not (set(expected)&set(held)),
             "unexpected or missing local project")
        verified = {}
        isolated={}
        for slug,req in projects.items():
            if slug in held:
                anchor=held[slug]
                need((anchor["id"],anchor["revision"])==(req["id"],req["revision"]) and
                     preserve.seal(self.root,req,containers("supabase-manager-"+slug))==anchor["seal"],
                     "preserved project or workload changed")
                isolated[slug]=dict(seal=anchor["seal"],state="STOPPED",databaseVerified=False)
                continue
            anchor = expected[slug]
            need(set(anchor) == {"id","system"} and req["id"] == anchor["id"] and "preservedCatalog" not in req and
                 re.fullmatch("[0-9a-f]{64}",req.get("proof","")), "local project ID or deployment proof changed")
            need(re.fullmatch("[a-z0-9][a-z0-9-]{0,62}",slug) and
                 re.fullmatch("[1-9][0-9]{0,19}",anchor["system"]), "invalid project identity")
            project="supabase-manager-"+slug
            current=containers(project)
            if held:
                preserve.isolated_mounts(self.root,slug,current)
            before=check_workloads(req,current,time.time())
            if req["status"]=="STOPPED":
                cold_capacity(self.root,slug,current["db"])
            env = dict(PATH=os.environ["PATH"],PROJECT_ROOT=self.root,DOCKER_HOST=SOCKET)
            inspection={k:req[k] for k in ("id","slug","revision","status","proof")}
            inspection["system"]=anchor["system"]
            info = decode(command([self.host.kit/"bin/provisioner","inspect-upgrade"],
                        slug+" database identity, project configuration and function inventory",
                        env=env, data=encode(inspection),timeout=320))
            need(info["system"] == anchor["system"], "PostgreSQL system identifier changed")
            workloads = containers(project)
            cold=req["status"]=="STOPPED"
            need(workloads["db"]["Id"] == info["container"] and workloads["db"]["Image"]==info["image"] and
                 check_workloads(req,workloads,time.time())==before and
                 (bool(re.fullmatch("[0-9a-f]{64}",info.get("coldSHA256","")))==cold),
                 "project service or database changed during inspection")
            if capture is not None and slug==capture["slug"]:
                need(not cold and "storage" in workloads and environment(workloads["storage"]).get("STORAGE_BACKEND")=="s3",
                     "R2 capture requires a running Storage project")
                capture["input"]=dict(request=inspection,binding=info,storage=workloads["storage"]["Id"])
            verified[slug] = dict(revision=req["revision"], system=info["system"], inventory=info["inventory"],
                                  workloads=before, image=info["image"], template=info["template"], assets=info["assets"],
                                  storedHealth=req["health"], observedHealth="STOPPED" if cold else "HEALTHY",
                                  coldSHA256=info.get("coldSHA256"))
        result=dict(projects=verified, functions="preserve", management="local")
        if held:
            need(any(p["observedHealth"]=="HEALTHY" for p in verified.values()),
                 "preservation requires a verified running project")
            result["preservedStopped"]=isolated
        return result

    def stop(self, reverse):
        self.validate(self.current(),reverse)
        for name in NAMES:
            docker("stop","--time","40",self.initial[name])
        self.frozen(reverse)

    def interrupted(self):
        current=self.current()
        evidence={}
        for name,c in current.items():
            candidate=bool(environment(c).get("SBI_UPGRADE_GATE" if name=="manager" else "SBI_PRESERVE_PROJECTS"))
            self.validate({name:c},candidate)
            state=c["State"]["Status"]
            need(state in ("exited","created") or name=="provisioner" and state=="running",
                 "Manager must be inactive and all Installer containers accounted for")
            evidence[name]=[c["Id"],candidate,state]
        return evidence

    def suspend(self,evidence):
        if evidence["provisioner"][2]=="running":
            docker("stop","--time","40",evidence["provisioner"][0])
        after=self.interrupted()
        need(all(after[k][:2]==v[:2] and after[k][2]!="running" for k,v in evidence.items()),
             "service changed during recovery")

    def restore(self,pin):
        state=self.interrupted()
        need(all(v[2]!="running" for v in state.values()),"service restarted")
        for name in reversed(NAMES):
            if state[name][1]:
                self.compose(False,"up","-d","--no-deps","--no-build","--pull","never","--force-recreate",name)
            else:
                docker("start",state[name][0])
            if name=="provisioner":
                wait_for(lambda:healthy(self.current()[name]),"original Provisioner unavailable")

    def frozen(self, reverse):
        current = self.current()
        self.validate(current,reverse)
        need(all(c["Id"] == self.initial[k] and c["State"]["Status"] == "exited" and
                 not c["State"]["OOMKilled"] for k,c in current.items()), "unexpected service during staging")

    def stage(self, target, original):
        # Explicitly reuse the old image UID, no network, ports or dependent services.
        # Pass values via inherited environment names and the second copy of the key via stdin.
        args = ["run","--rm","-i","--pull","never","--network","none","--read-only","--cap-drop","ALL",
                "--security-opt","no-new-privileges","--tmpfs","/tmp:mode=1777",
                "--mount","type=volume,src="+self.volume+",dst="+DATA+",volume-nocopy",
                "--mount","type=bind,src="+str(self.host.kit/"bin/manager")+",dst=/sbi-manager,readonly",
                "--entrypoint","/sbi-manager"]
        from installer_host import manager_environment
        settings = manager_environment(self.env, Path(DATA)/"manager.db")
        for key in settings:
            args.extend(["--env",key])
        args.append(self.config["images"]["manager"])
        args.extend(["stage-rollback",DATA+"/"+original.parent.name+"/manager.db"] if original else ["stage-upgrade"])
        args.append(DATA+"/"+target.name)
        docker(*args,data=self.host.master,env=dict(settings,PATH=os.environ["PATH"]),timeout=240)

    def activate(self, candidate, pin):
        if candidate:
            publish(self.override,encode(overlay(self.host.kit,pin,self.policy)))
        self.frozen(not candidate)
        for name in reversed(NAMES):
            need(self.source() == self.config,"Installer files changed before recreate")
            self.compose(candidate,"up","-d","--no-deps","--no-build","--pull","never","--force-recreate",name)
            if name == "provisioner":
                wait_for(lambda:healthy(self.current()[name]),"Provisioner unavailable")


def survey_service(kit, target):
    from types import SimpleNamespace
    from installer_upgrade import safe_db

    need(set(target) in ({"project"},{"project","replay"}), "expected project and optional replay")
    service=Compose(SimpleNamespace(kit=kit,target=target,journal={},state=None),audit=True)
    safe_db(service.db)
    return service


def audit_compose(kit, target):
    """Non-authorizing survey for hosts without a complete escrow/backup profile.

    Never supply a key from the running service as an independent proof. This
    survey is intentionally incapable of returning approval or project IDs.
    """
    from contextlib import closing
    import sqlite3
    from installer_host import Stop

    target=dict(target)
    held=target.pop("preserveStopped",[])
    need(isinstance(held,list) and len(held)<=64 and all(preserve.slug_ok(s) for s in held) and
         len(set(held))==len(held),"expected exact preserved stopped slugs")
    svc=survey_service(kit,target)
    svc.check(False,False)
    initial=svc.describe()
    with closing(sqlite3.connect(svc.db.as_uri()+"?mode=ro",uri=True)) as db:
        db.execute("PRAGMA query_only=ON")
        db.execute("BEGIN")
        schema,admins,busy=db.execute("""SELECT (SELECT max(version) FROM schema_migrations),
            (SELECT count(*) FROM admins),(SELECT count(*) FROM operations WHERE status NOT IN
            ('SUCCEEDED','FAILED','ROLLED_BACK','CANCELLED'))+(SELECT count(*) FROM project_configuration_leases)
            """).fetchone()
        need(schema==64 and admins==1, "unsupported Manager schema or account count")
        if busy:
            from installer_history import evidence
            starts={name:state[1] for name,state in initial["services"].items()}
            report=evidence(db,starts)
            need(initial==svc.describe(),"Installer changed during history survey")
            return dict(authorized=False,history=report["records"],nextAction="history-plan")
        rows=db.execute("""SELECT p.slug,p.id,p.status,p.health,p.updated_at,p.services_json,
            p.config_revision,p.last_good_revision,d.mode,d.node_id,d.generation,
            (SELECT count(*) FROM database_backups WHERE project_id=p.id AND scope='local')
            FROM projects p LEFT JOIN project_deployments d ON d.project_id=p.id ORDER BY p.slug""").fetchall()
        saved={pid:db.execute("SELECT config_json FROM project_configuration WHERE project_id=?",(pid,)).fetchone()[0]
               for slug,pid,*_ in rows if slug in held}
    need(rows and len(rows)==len({row[0] for row in rows}),"empty or duplicate project registration")
    if held:
        need(set(held)<{row[0] for row in rows} and any(row[2]=="RUNNING" for row in rows),
             "missing preservation target or running project")
    summary={}
    for slug,pid,status,health,updated,services,rev,last,mode,node,generation,backups in rows:
        need(re.fullmatch("[a-z0-9][a-z0-9-]{0,62}",slug), "invalid deployment name")
        item=summary[slug]=dict(state=status,storedHealth=health,revision=rev,localPoints=backups)
        try:
            need((mode,node,generation)==("standalone","local",1) and rev==last and rev>0,
                 "deployment or last-good revision differs")
            req=dict(slug=slug,id=pid,revision=rev,status=status,health=health,updatedAt=updated,services=decode(services))
            current=containers("supabase-manager-"+slug)
            if slug in held:
                req["preservedCatalog"],delta=preserve.catalog(services,saved[pid],rev)
                item["serviceDifferences"]=delta
                item.update(preserved=True,databaseVerified=False,seal=preserve.seal(svc.root,req,current))
                continue
            if held:
                preserve.isolated_mounts(svc.root,slug,current)
            check_workloads(req,current,time.time())
            item["docker"]="stopped" if status=="STOPPED" else "healthy"
            path=Path(svc.root)/slug/"project.json"
            need(path.is_absolute() and path.resolve(strict=True)==path and path.is_file() and
                 path.stat().st_nlink==1 and path.stat().st_size<=16<<20, "untrusted project metadata")
            metadata=decode(path.read_bytes())
            need(metadata["projectId"]==pid and metadata["slug"]==slug, "project identity conflict")
            item["metadataRevision"]=metadata["revision"]
            item["registered"]=bool(re.fullmatch("[1-9][0-9]{0,19}",metadata.get("backupSystemId","")))
            need(metadata.get("rotation") is None and metadata["revision"]==rev and
                 metadata["configuration"]["revision"]==rev, "rotation or runtime revision conflict")
            need(item["registered"],"no prior database identity registration")
        except Stop as error:
            item["blocked"]=str(error)
        except (OSError,KeyError,TypeError,ValueError):
            item["blocked"]="incomplete local evidence"
    need(initial==svc.describe(),"Installer changed during read-only survey")
    return dict(authorized=False,tag=svc.inputs.tag,schema=schema,externalEnv=bool(svc.inputs.env),
                serviceHashes="matched",projects=summary)

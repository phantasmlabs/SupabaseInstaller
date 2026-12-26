"""Upgrade only the two local Installer services. Never run Compose in a tenant project."""
import hmac
import os
from pathlib import Path
import re

from installer_host import (absent, bound_process, command, decode, digest, encode, file_sha, need,
                            publish, trusted, unique, wait_for)

LABEL = "com.docker.compose."
DATA = "/var/lib/supabase-manager"
SOCKET = "unix:///var/run/docker.sock"
NAMES = ("manager", "provisioner")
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


def mount(c, dest):
    items = [m for m in c["Mounts"] if m["Destination"] == dest]
    need(len(items) == 1, "missing or ambiguous mount")
    return items[0]


def healthy(c):
    state = c["State"]
    return (state["Status"] == "running" and not state["Paused"] and
            state.get("Health", {}).get("Status", "healthy") == "healthy")


def overlay(kit, pin):
    services = {}
    for name in NAMES:
        env = (dict(SBI_EXPECT_EXISTING_MANAGER="1", SBI_UPGRADE_GATE=pin)
               if name == "manager" else dict(SBI_PRESERVE_PROJECTS="1"))
        services[name] = dict(environment=env, volumes=[dict(type="bind", source=str(kit/"bin"/name),
            target=BIN+name, read_only=True, bind=dict(create_host_path=False))])
    return {"services": services}


def fingerprint(c, name, kit, pin):
    """The only permitted changes to an existing container are the kit binary and switches."""
    config = c["Config"]
    env = environment(c)
    mounts = [m for m in c["Mounts"] if m["Destination"] != BIN+name]
    expected = overlay(kit, pin)["services"][name]["environment"]
    if pin:
        m = mount(c, BIN+name)
        need(m["Source"] == str(kit/"bin"/name) and m["Type"] == "bind" and not m["RW"]
             and all(env.get(k) == v for k, v in expected.items()), "wrong binary or upgrade switches")
        for k in expected:
            del env[k]
    else:
        need(len(mounts) == len(c["Mounts"]) and not env.get("SBI_UPGRADE_GATE") and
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
                   sorted(mounts, key=lambda m:m["Destination"]), sorted(c["NetworkSettings"]["Networks"])])


class Compose:
    names = list(NAMES)

    def __init__(self, host):
        self.host = host
        t = host.target
        self.project = t["project"]
        need(set(t) == {"project","projects"} and t["projects"] and
             re.fullmatch("[a-z0-9][a-z0-9_-]*", self.project) and
             not any(self.project == "supabase-manager-"+s for s in t["projects"]),
             "invalid local target")
        current = self.current()
        labels = current["manager"]["Config"]["Labels"]
        self.override = host.state/"installer.compose.json"
        self.base = host.journal.get("original")
        if not self.base:
            self.base = dict(files=labels[LABEL+"project.config_files"].split(","),
                             directory=labels[LABEL+"project.working_dir"])
        self.cwd = trusted(self.base["directory"], directory=True)
        self.files = [trusted(name) for name in self.base["files"]]
        need(len(set(self.files)) == len(self.files) and self.override not in self.files and
             re.fullmatch(r"[/A-Za-z0-9_.-]+", str(host.kit)), "invalid Compose paths")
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
        need(self.config == self.base.get("config", self.config), "original Compose files or images changed")

    def current(self):
        values = containers(self.project)
        need(set(values) == set(NAMES), "unknown Installer Compose service")
        return values

    def compose(self, candidate, *args):
        cmd = ["compose","--project-directory",str(self.cwd),"-p",self.project]
        for path in self.files + ([self.override] if candidate else []):
            cmd.extend(["-f",str(path)])
        return docker(*cmd,*args,cwd=self.cwd,timeout=150)

    def source(self):
        rendered = decode(self.compose(False,"config","--format","json"))
        need(set(rendered["services"]) == set(NAMES), "unsupported Installer stack")
        images = {}
        for name,service in rendered["services"].items():
            need(not service.get("profiles") and service["image"].startswith("supabase-"+name+":"),
                 "unexpected Installer image")
            image, = decode(docker("image","inspect",service["image"]))
            images[name] = image["Id"]
        env = self.cwd/".env"
        return dict(render=digest(rendered), images=images, files=[file_sha(p) for p in self.files],
                    env=None if absent(env) else file_sha(trusted(env, private=True)))

    def original(self):
        return dict(self.base, config=self.config, containers=self.pins)

    def validate(self, current, candidate):
        need(self.source() == self.config, "Installer source configuration changed")
        pin = self.host.journal["pin"] if candidate else None
        paths = self.files[:]
        if candidate:
            need(trusted(self.override,private=True).read_bytes() == encode(overlay(self.host.kit,pin)),
                 "Installer override changed")
            paths.append(self.override)
        hashes = unique([line.split() for line in self.compose(candidate,"config","--hash=*").decode().splitlines()])
        for name,c in current.items():
            labels = c["Config"]["Labels"]
            need(labels[LABEL+"config-hash"] == hashes[name] and
                 labels[LABEL+"project.config_files"] == ",".join(map(str,paths)) and
                 labels[LABEL+"project.working_dir"] == str(self.cwd) and
                 c["Image"] == self.config["images"][name] and
                 fingerprint(c,name,self.host.kit,pin) == self.pins[name],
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

    def runtime(self, report):
        expected = self.host.target["projects"]
        projects = {p["slug"]:p for p in report["projects"]}
        need(len(projects) == len(report["projects"]) and set(expected) == set(projects),
             "unexpected or missing local project")
        verified = {}
        for slug,req in projects.items():
            anchor = expected[slug]
            need(set(anchor) == {"id","system"} and req["id"] == anchor["id"], "local project ID changed")
            env = dict(PATH=os.environ["PATH"],PROJECT_ROOT=self.root,DOCKER_HOST=SOCKET)
            info = decode(command([self.host.kit/"bin/provisioner","inspect-upgrade"],
                        "database binding, project keys and function inventory", env=env, data=encode(req)))
            need(info["system"] == anchor["system"], "PostgreSQL system identifier changed")
            workloads = containers("supabase-manager-"+slug)
            need(workloads["db"]["Id"] == info["container"] and all(healthy(c) for c in workloads.values()),
                 "project health or database container changed")
            verified[slug] = dict(revision=req["revision"], system=info["system"], inventory=info["inventory"],
                                  workloads=digest({k:[c["Id"],c["Image"],c["State"]["StartedAt"],c["Mounts"]]
                                                    for k,c in workloads.items()}))
        return dict(projects=verified, functions="preserve", management="local")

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
            publish(self.override,encode(overlay(self.host.kit,pin)))
        self.frozen(not candidate)
        for name in reversed(NAMES):
            need(self.source() == self.config,"Installer files changed before recreate")
            self.compose(candidate,"up","-d","--no-deps","--no-build","--pull","never","--force-recreate",name)
            if name == "provisioner":
                wait_for(lambda:healthy(self.current()[name]),"Provisioner unavailable")

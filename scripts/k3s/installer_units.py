"""Scoped systemd overrides. Keep the original unit, sandbox, groups and credentials intact."""
import os
from pathlib import Path
import re
import time

from installer_host import absent, command, digest, file_sha, need, publish, sync_dir, trusted, unique
from installer_layout import DEFAULT

MANAGER = "sbi-standard-manager.service"
SERVERS, GUARD, SOCKET = DEFAULT.servers, DEFAULT.guard, DEFAULT.socket
CREDENTIALS = Path("/run/credentials")/MANAGER
DATA = Path("/var/lib/sbi-standard-manager")
STAGE = Path("/run/systemd/system")/(MANAGER+".d")/"zzzz-sbi-stage.conf"
ABS = r"/[a-zA-Z0-9_./@-]+"


def system(*args, timeout=90):
    return command(["systemctl","--no-pager",*args],"systemd "+args[0],timeout=timeout).decode().strip()


def prop(unit, name):
    # Query the instantiated pattern without triggering the Accept=yes socket.
    return system("show",unit.replace("@.","@sbi-inspect."),"--property="+name,"--value")


def process(unit):
    pid = int(prop(unit,"MainPID"))
    need(pid > 1 and prop(unit,"ActiveState")=="active", "Installer service not active")
    return Path("/proc")/str(pid)


def proc_env(pid):
    return unique([s.split("=",1) for s in (pid/"environ").read_text().split("\0") if s])


def parse_env(path):
    lines = trusted(path,private=True).read_text().splitlines()
    values = unique([line.split("=",1) for line in lines if line and not line.startswith("#")])
    need(all(re.fullmatch("[A-Z][A-Z0-9_]*",k) and not re.search(r"""[\s"'\\]""",v)
             for k,v in values.items()), "unsupported service environment syntax")
    return values


def install(path, content):
    trusted(path.parent.parent,directory=True)
    path.parent.mkdir(mode=0o755,exist_ok=True)
    trusted(path.parent,directory=True)
    publish(path,content,0o644)


def remove(path, content):
    need(trusted(path).read_bytes()==content,"Installer service override changed")
    path.unlink()
    sync_dir(path.parent)


def guard_units(layout):
    return system("list-units","--plain","--full","--no-legend",
                  "--state=active,activating,deactivating,failed",layout.guard.replace("@.","@*."))


def idle_guard(layout=DEFAULT):
    need(prop(layout.socket,"ActiveState")=="active" and not guard_units(layout),
          "cluster guard unavailable or operation in progress")


def guard_state(layout, peer):
    layout.check_guard_socket()
    st=layout.guard_path.lstat()
    values=system("show",layout.socket,
                  "--property=InvocationID,NAccepted,NConnections,ActiveState,SubState,Result,NeedDaemonReload")
    status=unique([line.split("=",1) for line in values.splitlines()])
    server=prop(layout.servers,"InvocationID")
    need(all(re.fullmatch("[0-9a-f]{32}",v) and int(v,16) for v in (server,status["InvocationID"])) and
         process(layout.servers)==peer and status["ActiveState"]=="active" and status["SubState"]=="listening"
         and status["Result"]=="success" and status["NeedDaemonReload"]=="no",
         "guard listener or project server changed")
    origin=(status["InvocationID"],st.st_dev,st.st_ino,server,peer.name,peer.stat().st_uid)
    return origin,int(status["NAccepted"]),int(status["NConnections"])


def before_inspection(layout, peer):
    idle_guard(layout)
    origin,accepted,connections=guard_state(layout,peer)
    need(not connections and accepted>=0,"guard already in use")
    return origin,accepted


def finish_inspection(layout, peer, before, calls):
    # Accept=yes publishes the reply before systemd has reaped the Python
    # process. Only the last instance of this exact RPC may still be exiting.
    origin,accepted=before
    total=accepted+calls
    last=layout.guard.replace("@.",f"@{total-1}-{origin[-2]}-{origin[-1]}.")
    deadline=time.monotonic()+2
    while True:
        current,count,connections=guard_state(layout,peer)
        need(current==origin and count==total and connections in (0,1),
             "unexpected guard connection or changed inspection peer")
        rows=guard_units(layout).splitlines()
        if not rows and not connections:
            break
        need(not rows or (len(rows)==1 and rows[0].split()[:3] in
             ([last,"loaded","active"],[last,"loaded","deactivating"])),
             "failed or unrelated guard instance")
        need(time.monotonic()<deadline,"inspection guard did not exit")
        time.sleep(0.05)
    idle_guard(layout)
    need(guard_state(layout,peer)==(origin,total,0),"guard changed after inspection")


def replace_command(original, name, binary, layout=DEFAULT):
    args = original.split()
    need(" ".join(args)==original and all(re.fullmatch(r"[-/a-zA-Z0-9_.$@{}]+",part) for part in args)
         and re.fullmatch(ABS,str(binary)), "unsupported Installer command syntax")
    if name=="manager":
        need(args==[str(layout.binary)], "wrong existing Manager")
        return str(binary),Path(args[0])
    need(args[:3]==["/usr/bin/python3","-I","-B"] and len(args)>=4 and re.fullmatch(ABS,args[3])
         and Path(args[3]).name==name+".py", "unexpected Python service")
    if layout.root:
        layout.check_command(name,args)
    return " ".join([*args[:3],str(binary),*args[4:]]),Path(args[3])


def effective(unit, expected):
    value = prop(unit,"ExecStart")
    need(value.count("argv[]=")==1 and "argv[]="+expected+" ;" in value and
         prop(unit,"NeedDaemonReload")=="no" and prop(unit,"LoadState")=="loaded",
         "effective service command or unit changed")


def files(unit):
    return [Path(prop(unit,"FragmentPath")),*map(Path,prop(unit,"DropInPaths").split())]


class Unit:
    def __init__(self, host, unit, name, layout=DEFAULT):
        self.unit = unit
        self.layout = layout
        self.path = Path("/etc/systemd/system")/(unit+".d")/"zz-sbi-installer.conf"
        self.target = host.kit/("bin/manager" if unit==MANAGER else "scripts/k3s/"+name+".py")
        self.name = name
        self.original_files = [p for p in files(unit) if p!=self.path]
        parts = [trusted(p).read_text() for p in self.original_files]
        if layout.root:
            layout.check_unit(unit,self.original_files,parts)
        text = "\n".join(parts)
        lines = re.findall(r"(?m)^ExecStart=(.*)$",text)
        if layout.root and unit==MANAGER:
            # The base unit and the project's single reset were checked separately.
            lines = lines[-1:]
        need(len(lines)==1 and lines[0] and not re.search(
            r"(?m)^(Exec(StartPre|StartPost|Stop|StopPost|Condition)|RootDirectory|RootImage|StandardInputData)=",text),
            "custom hooks or service layout require review")
        need(not any(s in text for s in ("SBI_STANDARD_VIEW","SBI_UPGRADE_GATE","SBI_WORKER_BUDGET","SBI_STAGE_CREDENTIAL","SBI_PROJECT_CONTROL")),
             "preexisting Installer controls")
        self.old = lines[0]
        self.new,self.executable = replace_command(self.old,name,self.target,layout)
        self.env_paths = []
        for raw in re.findall(r"(?m)^EnvironmentFile=(.*)$",text):
            path = Path(raw.removeprefix("-"))
            need(re.fullmatch(ABS,str(path)), "unsafe EnvironmentFile")
            self.env_paths.append((path,raw.startswith("-")))
        self.source = self.original()

    def original(self):
        loaded = [p for p in files(self.unit) if p!=self.path]
        need(loaded==self.original_files, "unit file list changed")
        inputs = {str(p):file_sha(trusted(p)) for p in loaded}
        for path,optional in self.env_paths:
            inputs[str(path)] = None if optional and absent(path) else file_sha(trusted(path))
        inputs[str(self.executable)] = file_sha(trusted(self.executable))
        if self.name!="manager":
            for path in self.executable.parent.glob("*.py"):
                inputs[str(path)] = file_sha(trusted(path))
        return digest(inputs)

    def content(self, variables):
        lines = ["[Service]", "ExecStart=", "ExecStart="+self.new]
        for key,value in sorted(variables.items()):
            need(re.fullmatch("SBI_[A-Z_]+",key) and re.fullmatch(r"[-:a-zA-Z0-9_=]+",value),
                 "invalid unit override")
            lines.append("Environment="+key+"="+value)
        return ("\n".join(lines)+"\n").encode()

    def check(self, candidate, variables, running, failed_ok=False):
        need(self.original()==self.source,"service definition, environment or rollback binary changed")
        if candidate:
            need(self.path in files(self.unit) and trusted(self.path).read_bytes()==self.content(variables),
                 "wrong service override")
        else:
            need(absent(self.path),"unexpected service override")
        effective(self.unit,self.new if candidate else self.old)
        if self.unit==self.layout.guard:
            return None
        if not running:
            states=("inactive","failed") if failed_ok else ("inactive",)
            need(prop(self.unit,"ActiveState") in states and prop(self.unit,"MainPID")=="0",
                 "service was restarted")
            return None
        proc = process(self.unit)
        argv = (proc/"cmdline").read_bytes().decode().rstrip("\0").split("\0")
        env = proc_env(proc)
        expected = (self.new if candidate else self.old).split()
        expected = [env[arg[2:-1]] if arg.startswith("${") and arg.endswith("}") else arg for arg in expected]
        need(argv==expected and (self.unit!=MANAGER or
             os.path.samefile(proc/"exe", self.target if candidate else self.executable)),
             "service process differs from its configured command")
        for key,value in variables.items():
            need(env.get(key)==value if candidate else
                 env.get(key, "0" if key=="SBI_EXPECT_EXISTING_MANAGER" else "") ==
                 ("0" if key=="SBI_EXPECT_EXISTING_MANAGER" else ""), "unexpected live Installer setting")
        return prop(self.unit,"InvocationID")


def stage(host, target, original):
    """Use the same DynamicUser, StateDirectory and original LoadCredential projection."""
    action = ["stage-rollback-monitor",str(DATA/original.parent.name/"manager.db")] if original else ["stage-upgrade"]
    key = host.cfg["masterFile"]
    need(re.fullmatch(ABS,key) and absent(STAGE),"unsafe escrow path or existing temporary override")
    argv = " ".join([str(host.kit/"bin/manager"),*action,str(DATA/target.name)])
    content = ("\n".join(["[Service]","Type=oneshot","Restart=no","TimeoutStartSec=240",
                  "ExecStart=","ExecStart="+argv,"LoadCredential=upgrade-key:"+key,
                  "Environment=SBI_STAGE_CREDENTIAL=1","StandardInput=null"])+"\n").encode()
    install(STAGE,content)
    try:
        system("daemon-reload")
        effective(MANAGER,argv)
        need(prop(MANAGER,"Type")=="oneshot" and prop(MANAGER,"Restart")=="no" and
             prop(MANAGER,"ActiveState")=="inactive","unsafe staging unit")
        system("start",MANAGER,timeout=260)
        need(prop(MANAGER,"ActiveState")=="inactive" and prop(MANAGER,"Result")=="success"
             and prop(MANAGER,"ExecMainStatus")=="0", "Manager staging failed")
    finally:
        remove(STAGE,content)
        system("daemon-reload")

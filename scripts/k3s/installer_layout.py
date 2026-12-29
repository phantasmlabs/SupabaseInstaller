"""Resolve an existing systemd project from the Manager's private binding, never caller-supplied paths."""
from dataclasses import dataclass
import grp
from pathlib import Path
import re
import stat

from installer_host import decode, need, trusted
import standard_manager_install as manager


@dataclass(frozen=True)
class Layout:
    servers: str
    guard: str
    socket: str
    control: Path
    join: Path
    local: Path
    starter: Path
    root: Path = None
    project: str = ""

    @property
    def guard_path(self):
        return Path("/run") / self.socket.replace(".socket", ".sock")

    @property
    def group(self):
        return "sbi-"+self.project+"-control"

    @property
    def binary(self):
        return self.root/"manager" if self.root else manager.BINARY

    def verify_join(self, env, identity):
        expected = {k: identity[v] for k,v in (("PROJECT","name"),("NAMESPACE","namespace"),
                    ("OPERATION","operation"),("CLUSTER","cluster"),("NAMESPACE_UID","namespaceUID"))}
        need(all(value and env["SBI_JOIN_"+k]==value for k,value in expected.items()),
             "project, namespace or cluster registration differs from the upgrade target")
        if self.root:
            need(set(env)=={"SBI_JOIN_"+k for k in expected} |
                 {"SBI_JOIN_SERVER","SBI_OFFLINE_DIR","SBI_BUNDLE_DIGEST","SBI_MANAGER_GID"} and
                 re.fullmatch("[a-f0-9]{64}",env["SBI_BUNDLE_DIGEST"]) and
                 env["SBI_MANAGER_GID"]==str(grp.getgrnam(self.group).gr_gid) and
                 int(env["SBI_MANAGER_GID"])>0, "unexpected project group or join inputs")
            trust = decode(trusted(self.root/"binding.json",private=True).read_bytes())
            need(trust==dict(cluster=identity["cluster"],operation=identity["operation"],
                             bundle=env["SBI_OFFLINE_DIR"],digest=env["SBI_BUNDLE_DIGEST"],hosts=[]),
                 "independent guard trust differs from the project registration")
            trusted(self.starter,directory=True,private=True)

    def check_unit(self, unit, paths, texts):
        """Recognize only the existing, isolated, server-only layout and its Manager reset."""
        folder = Path("/etc/systemd/system")
        need(paths[0]==folder/unit, "unexpected dedicated unit source")
        # Reject continuations, leading whitespace and aliases that could hide directives.
        lines = [line for part in texts for line in part.splitlines()
                 if line.strip() and not line.lstrip().startswith(("#",";"))]
        need(all(line==line.strip() and not line.endswith("\\") and
                 re.fullmatch(r"(?:\[\w+\]|[A-Za-z]+=.*)",line) for line in lines),
             "ambiguous dedicated service syntax")
        def values(name):
            return [line.split("=",1)[1] for line in lines if line.startswith(name+"=")]
        need(not any(values(key) for key in
                 ("Alias","Also","BindsTo","PartOf","OnFailure","OnSuccess","Conflicts","Upholds",
                  "Requisite","PropagatesStopTo","ExecReload","RootDirectory","RootImage","Service")) and
             not any(line.startswith("Exec") and not line.startswith("ExecStart=") for line in lines),
             "unsupported dedicated service hooks or dependencies")
        expected = {}
        if unit==manager.UNIT:
            need(paths==[folder/unit,folder/(unit+".d")/(self.project+".conf")] and
                 re.findall(r"(?m)^ExecStart=(.*)$",texts[0])==[str(manager.BINARY)] and
                 re.findall(r"(?m)^ExecStart=(.*)$",texts[1])==["",str(self.binary)],
                 "expected the original Manager and one project-specific command reset")
            expected = dict(Wants=[self.servers],After=[self.servers],
                            EnvironmentFile=[str(manager.ROOT/"manager.env")],
                            StateDirectory=[manager.STATE.name],User=["sbi-std-manager"],DynamicUser=["yes"],
                            LoadCredential=[f"{name}:{manager.ROOT/name}" for name in ("binding","token")])
        elif unit==self.servers:
            expected = dict(Requires=[self.socket],After=["network-online.target "+self.socket],
                            EnvironmentFile=[str(self.join)],StateDirectory=[self.local.name],
                            RuntimeDirectory=[self.control.parent.name],User=["sbi-project-join"])
        elif unit==self.guard:
            expected = dict(EnvironmentFile=[str(self.join)],StandardInput=["socket"],StandardOutput=["socket"],
                            BindReadOnlyPaths=[str(self.root/"binding.json")+":/run/sbi-starter-trust.json"],
                            BindPaths=[str(self.starter)+":/var/lib/sbi-starter-join"],
                            ReadWritePaths=["/var/lib/sbi/v3/"+self.project+" /var/lib/sbi-starter-join"])
            need([v for v in values("Environment") if "SBI_STARTER_TRUST" in v]==
                 ["SBI_STARTER_TRUST=/run/sbi-starter-trust.json"],
                 "missing guard trust projection")
        else:
            need(unit==self.socket, "unknown dedicated service")
            expected = dict(ListenStream=[str(self.guard_path)],Accept=["yes"],SocketMode=["0660"],
                            SocketGroup=["sbi-project-join"])
        for key in ("Wants","Requires","After","BindPaths","BindReadOnlyPaths","EnvironmentFile","LoadCredential",
                    "Sockets","UnsetEnvironment","PassEnvironment","ListenDatagram","ListenSequentialPacket"):
            expected.setdefault(key,[])
        need(all(values(key)==items for key,items in expected.items()),"dedicated unit uses different service inputs")

    def check_command(self, name, argv):
        if name=="manager":
            return
        args = ["/usr/bin/python3","-I","-B",str(self.root/(name+".py"))]
        if name=="project_servers":
            args += ["--state",str(self.local),"--socket",str(self.control),"--guard-socket",str(self.guard_path)]
            for flag,source in (("gid","MANAGER_GID"),("project","JOIN_PROJECT"),("namespace","JOIN_NAMESPACE"),
                    ("namespace-uid","JOIN_NAMESPACE_UID"),("cluster","JOIN_CLUSTER"),("operation","JOIN_OPERATION"),
                    ("server","JOIN_SERVER"),("bundle","OFFLINE_DIR"),("digest","BUNDLE_DIGEST")):
                args.extend(["--"+flag,"${SBI_"+source+"}"])
        need(argv==args,"unexpected dedicated script, state, socket or project arguments")

    def check_guard_socket(self):
        p = self.guard_path
        st = p.lstat()
        need(p.resolve(strict=True)==p and stat.S_ISSOCK(st.st_mode) and stat.S_IMODE(st.st_mode)==0o660
             and st.st_uid==0 and st.st_gid==grp.getgrnam("sbi-project-join").gr_gid,
             "wrong node guard socket credentials")


DEFAULT = Layout("sbi-project-servers.service","sbi-project-guard@.service","sbi-project-guard.socket",
                 Path(manager.CONTROL),Path("/etc/sbi/manager/join.env"),Path("/var/lib/sbi-project-join"),
                 Path("/var/lib/sbi-starter-join"))


def resolve(control, binding, identity, api):
    project = identity["name"]
    need(all(identity[k] and binding[k]==identity[k] for k in ("name","namespace","operation","cluster"))
         and binding["api"]==api and binding["tokenFile"]==str(manager.CREDENTIALS/"token") and
         re.fullmatch("[a-z][a-z0-9-]{0,18}[a-z0-9]",project) and re.fullmatch("[a-f0-9]{32}",identity["operation"]),
         "Manager binding differs from reviewed project")
    if control==str(DEFAULT.control):
        return DEFAULT
    prefix = "sbi-"+project
    root = Path("/opt")/(prefix+"-control")
    layout = Layout(prefix+"-servers.service",prefix+"-guard@.service",prefix+"-guard.socket",
                    Path("/run")/(prefix+"-join")/"control.sock",root/"join.env",
                    Path("/var/lib")/(prefix+"-join"),Path("/var/lib")/(prefix+"-starter"),root,project)
    need(control==str(layout.control) and project!="project" and identity["namespace"]==prefix,
         "unknown or foreign project control socket")
    return layout

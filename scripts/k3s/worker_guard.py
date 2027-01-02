"""Fixed, socket-activated proof for one standard project's metadata Worker.

The privileged side accepts no request data. Only the DynamicUser child sees
the request, after projection. No credentials, descriptors or source cross over.
"""
import base64
from contextlib import contextmanager, nullcontext
import fcntl
import os
from pathlib import Path
import pwd
import re
import socket
import stat
import struct
import subprocess
import sys
from types import SimpleNamespace

HERE = Path(__file__).resolve().parent
sys.path.insert(0,str(HERE))
import checkpoint
import cluster_join
from installer_host import absent, decode, digest, encode, file_sha, need, trusted
import installer_standard as standard
import installer_units as units
import project_health
import project_starter
import standard_config
import standard_credentials
import v3_recovery
import worker_ledger
import v3_worker_limits as limits
from worker_inventory import grants, inventory, reply


class WorkerBusy(BlockingIOError):
    """Only contention on the enrolled Worker's directory lock."""


class Files:
    def __init__(self, operation, *, kit=None):
        self.kit = kit if kit is not None else HERE.parents[1]
        need(re.fullmatch("[0-9a-f]{32}",operation),"invalid project operation")
        self.op = operation
        self.name = "sbi-inventory-"+operation
        self.user = "sbi-"+base64.b32encode(bytes.fromhex(operation)).decode().rstrip("=").lower()
        self.socket = Path("/run")/(self.name+".sock")
        self.home = Path("/var/lib")/self.name
        self.scope = self.home/"scope.json"
        self.current = self.home/"current.json"
        self.listener = self.name+".socket"
        self.service = self.name+"@.service"
        self.writer = "sbi-changes-"+operation
        self.writer_socket = Path("/run")/(self.writer+".sock")
        self.writer_user = "sbc-"+self.user[4:]
        self.recovery = "sbi-realtime-"+operation

    def listeners(self,scope):
        return [self.listener]+([self.writer+".socket"] if scope.get("protocol")==2 else [])

    def timers(self,scope):
        return [self.recovery+".timer"] if scope.get("realtimeRecovery")==1 else []

    def lock(self, exclusive):
        trusted(self.home,directory=True,private=True)
        fd = os.open(self.home,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
        try:
            try:
                fcntl.flock(fd,(fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH)|fcntl.LOCK_NB)
            except BlockingIOError as error:
                raise WorkerBusy("Worker locked") from error
            need(os.path.samestat(os.fstat(fd),self.home.lstat()),"Worker state changed")
        except BaseException:
            os.close(fd)
            raise
        return fd

    def read_scope(self,pin):
        raw = trusted(self.scope,private=True).read_bytes()
        value = decode(raw)
        need(digest(value)==pin and value["target"]["identity"]["operation"]==self.op and
             value["kit"]==str(self.kit) and value["machine"]==file_sha(Path("/etc/machine-id")),
             "Worker scope changed")
        return value

    def access(self,pin):
        current = decode(trusted(self.current,private=True).read_bytes())
        need(set(current)=={"revision","event"} and type(current["revision"]) is int and
             0 < current["revision"] <= 100000 and re.fullmatch("[a-f0-9]{64}",current["event"]),
             "unknown Worker revision")
        need(absent(self.home/(str(current["revision"]+1)+".json")) and absent(self.home/"next.json"),
             "incomplete or changed Worker authorization")
        previous = digest(None)
        # Each approved handoff preserves the exact historical grant bytes.
        # A later revocation must never be mistaken for the old grant.
        handoffs = iter(self.read_scope(pin).get("handoffs",[]))
        boundary = next(handoffs,None)
        for number in range(1,current["revision"]+1):
            event = decode(trusted(self.home/(str(number)+".json"),private=True).read_bytes())
            owner = boundary["scope"] if boundary else pin
            need(event["scope"]==owner and type(event["revision"]) is int and event["revision"]==number
                 and (number==1)==(event["action"]=="install") and event["previous"]==previous
                 and event["permissions"]==grants(event["action"],event.get("allow"),event.get("budget")),
                 "broken Worker authorization chain")
            previous = digest(event)
            while boundary and number==boundary["revision"]:
                need(previous==boundary["grant"],"grant changed at Worker handoff")
                boundary = next(handoffs,None)
        need(boundary is None and previous==current["event"],"Worker authorization changed")
        if event["permissions"]:
            self.confirmed(pin)
        return event

    def confirmed(self,pin):
        activation = decode(trusted(self.home/"activation.json",private=True).read_bytes())
        need(trusted(self.home/"ready",private=True).read_text()==pin and activation["scope"]==pin and
             re.fullmatch("[0-9a-f]{32}",activation["active"]["services"][units.MANAGER]) and
             re.fullmatch("[0-9a-f]{64}",activation["identity"]),"Worker installation not confirmed")
        return activation

    def definitions(self,scope):
        pin = digest(scope)
        scripts = self.kit/"scripts/k3s"
        need(str(scripts).startswith("/opt/") and re.fullmatch(units.ABS,str(scripts)) and
             type(scope["gid"]) is int and scope["gid"]>0,"invalid Worker installation")
        # systemd allocates a per-project UID. '!' leaves the initial transition
        # to the fixed verifier, which launches the request handler with that UID.
        definitions = {self.listener: f"""[Unit]
Description=Local project inventory socket
[Socket]
ListenStream={self.socket}
SocketMode=0660
SocketGroup={scope['gid']}
Accept=yes
MaxConnections=2
RemoveOnStop=yes
[Install]
WantedBy=sockets.target
""".encode(), self.service: f"""[Unit]
Description=Verified project inventory
[Service]
User={self.user}
DynamicUser=yes
ExecStart=!/usr/bin/python3 -I -B {scripts}/worker_guard.py {self.op} {pin}
StandardInput=socket
StandardOutput=socket
StandardError=journal
Environment=PATH=/usr/local/bin:/usr/bin:/bin
Environment=HOME=/tmp
PrivateTmp=yes
PrivateDevices=yes
ProtectHome=yes
ProtectSystem=strict
NoNewPrivileges=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
UMask=0077
RuntimeMaxSec=60
""".encode()}
        if scope.get("protocol")==2:
            definitions[self.writer+".socket"] = definitions[self.listener].replace(
                str(self.socket).encode(),str(self.writer_socket).encode()).replace(b"inventory",b"change")
            definitions[self.writer+"@.service"] = definitions[self.service].replace(
                self.user.encode(),self.writer_user.encode()).replace(b"worker_guard.py",b"worker_executor.py").replace(
                b"Verified project inventory",b"Controlled project change").replace(b"RuntimeMaxSec=60",
                f"ReadWritePaths={self.home}/changes\nRuntimeMaxSec=240".encode())
        if self.timers(scope):
            need(scope.get("protocol")==2,"unsupported Realtime recovery protocol")
            definitions[self.recovery+".timer"] = b"""[Unit]
Description=Check the registered Realtime process
[Timer]
OnActiveSec=60s
OnUnitInactiveSec=60s
AccuracySec=5s
[Install]
WantedBy=timers.target
"""
            definitions[self.recovery+".service"] = f"""[Unit]
Description=Verify and restore a registered Realtime limit
[Service]
Type=oneshot
ExecStart=/usr/bin/python3 -I -B {scripts}/worker_realtime.py {self.op} {pin}
Environment=PATH=/usr/local/bin:/usr/bin:/bin
Environment=HOME=/tmp
PrivateTmp=yes
PrivateDevices=yes
ProtectHome=yes
ProtectSystem=strict
ReadWritePaths={self.home}/changes
NoNewPrivileges=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
UMask=0077
TimeoutStartSec=240
""".encode()
        return definitions

    def verify_files(self,scope):
        for unit,data in self.definitions(scope).items():
            path = Path("/etc/systemd/system")/unit
            need(trusted(path).read_bytes()==data and units.files(unit)==[path] and
                 units.prop(unit,"NeedDaemonReload")=="no","Worker unit or drop-in changed")
        for timer in self.timers(scope):
            need(units.prop(timer,"ActiveState")=="active" and
                 units.prop(timer,"UnitFileState")=="enabled","Worker recovery timer changed")
        for listener in self.listeners(scope):
            socket_path = self.socket if listener==self.listener else self.writer_socket
            info = socket_path.lstat()
            need(socket_path.resolve()==socket_path and stat.S_ISSOCK(info.st_mode) and info.st_uid==0 and
                 info.st_gid==scope["gid"] and stat.S_IMODE(info.st_mode)==0o660 and
                 units.prop(listener,"ActiveState")=="active" and
                 units.prop(listener,"Listen")==str(socket_path)+" (Stream)" and
                 units.prop(listener,"UnitFileState")=="enabled","Worker socket changed")


def manager_peer(scope, peer=None):
    proc = units.process(units.MANAGER)
    uid = proc.stat().st_uid
    env = units.proc_env(proc)
    invocation = units.prop(units.MANAGER,"InvocationID")
    need(uid>0 and (peer is None or peer==(int(proc.name),uid)) and
         os.path.samefile(proc/"exe",trusted(Path(scope["kit"])/"bin/manager")) and
         file_sha(proc/"exe")==scope["binary"] and
         env.get("SBI_PROJECT_INVENTORY")==scope["target"]["identity"]["operation"] and
         env.get("SBI_PROJECT_CONTROL")==scope.get("projectControl",{}).get("release") and
         env.get("MANAGER_PROJECT_ONLY")=="1" and env.get("MANAGER_MODE")=="cluster" and
         env.get("PROJECT_SERVERS_SOCKET")==scope["control"] and not env.get("CLUSTER_PROJECT_SOCKET_DIR") and
         env.get("SBI_EXPECT_EXISTING_MANAGER")=="1" and env.get("SBI_UPGRADE_GATE")==scope["gate"] and
         re.fullmatch("[0-9a-f]{32}",invocation) and env.get("INVOCATION_ID")==invocation and
         units.prop(units.MANAGER,"NeedDaemonReload")=="no" and units.process(units.MANAGER)==proc,
         "unrecognized Manager peer")
    for name in ("binding","token"):
        path = trusted(standard.manager.ROOT/name,private=True)
        need(standard_credentials.matches(name,path.read_bytes(),proc=proc),
             "project credential projection changed")
    return proc.name,uid,invocation


def check_inputs(scope):
    for unit,paths in scope["unitFiles"].items():
        need(list(map(str,units.files(unit)))==paths and units.prop(unit,"NeedDaemonReload")=="no",
             "bound service definition changed")
    for path,checksum in scope["inputs"].items():
        need(file_sha(trusted(path))==checksum,"bound service input changed")


def check_gateway(event):
    if event.get("budget"):
        proof = event["gateway"]
        need(file_sha(trusted(proof["file"]))==proof["sha256"],"approved gateway evidence changed")


def arguments(scope):
    target = scope["target"]
    ident = target["identity"]
    return SimpleNamespace(kubeconfig=str(standard.KUBE),starter_state=Path(scope["starter"]),
        project=ident["name"],cluster=ident["cluster"],namespace=ident["namespace"],
        namespace_uid=ident["namespaceUID"],operation=ident["operation"],server=scope["server"])


@contextmanager
def project(scope,*,exclusive=False,inventory_only=False):
    target=scope["target"]
    args=arguments(scope)
    check_inputs(scope)
    path = project_starter._state(args)
    # Protected controllers keep their shared tick lock. Serialize config
    # writers via the repository and Worker locks, never pause the election.
    protected = scope.get("witness") or scope.get("baseRuntime",{}).get("automatic")
    with (worker_ledger.project_lock(path,protected=bool(protected)) if exclusive else checkpoint.runtime_reader(path)), \
         (worker_ledger.project_lock(target["repository"]) if exclusive else nullcontext()):
        call,root,r = validate(scope,args,inventory_only=inventory_only)
        yield args,call,root,r
        unchanged(args,root)
        if protected:
            confirm_controller(call,root,scope["journal"],path)


def unchanged(args,root):
    need(standard.stable_snapshot(root,checkpoint.snapshot(project_starter._state(args))),
         "project changed during Worker operation")


def before_write(scope,args,call,root):
    unchanged(args,root)
    if root.get("pairedController"):
        confirm_controller(call,root,scope["journal"],project_starter._state(args),write_args=args)


def confirm_controller(call,root,pin,path,*,write_args=None):
    with checkpoint.runtime_preview(path) as lease:
        current = lease.read()
        need(standard.stable_snapshot(root,current),"project changed during controller check")
        r = current["evolution"]["ha"]
        if write_args is not None:
            # Capacity sampling and dry runs can outlive a witness lease.
            health = project_health.sample(write_args,call,current)
            standard.health_check(health,r["database"]["failover"]["anchor"]["name"],True)
            standard.controller_check(call,current,r,lease,pin,health=health)
        else:
            standard.controller_check(call,current,r,lease,pin)
        need(standard.stable_snapshot(current,lease.read()),"project changed during controller check")


def validate(scope,args,*,inventory_only=False):
    target = scope["target"]
    ident = target["identity"]
    path = project_starter._state(args)
    root = checkpoint.snapshot(path)
    r = root["evolution"]["ha"]
    if inventory_only:
        import compute_reads
        call,nodes,_ = cluster_join._cluster(args,batch_metadata=True)
        call = compute_reads.inventory_client(call,args.namespace,args.project)
    else:
        call,nodes,_ = cluster_join._cluster(args)
    standard.member_check(root,r,target,nodes)
    if r["database"]["failover"].get("generation"):
        import mixed_topology
        mixed_topology.election(call,r)
    need(bool(r["identity"]["witness"])==bool(scope.get("witness") or scope.get("baseRuntime",{}).get("automatic")),
         "Worker topology requires an approved handoff")
    registration = checkpoint.snapshot(trusted(Path(target["repository"])/"database-identity",
                                                directory=True,private=True))
    need(registration==dict(identity=ident,system=target["system"],version=1),
         "database registration changed")
    health = project_health.sample(args,call,root)
    if r["identity"]["witness"] is None:
        # A two-node writer already owns an exclusive directory lock.
        standard.health_check(health,r["database"]["failover"]["anchor"]["name"])
        need(digest(root)==scope["journal"],"project journal changed")
    else:
        with checkpoint.runtime_preview(path) as lease:
            need(standard.topology_pin(call,root,r,health,lease)==scope["journal"],"project journal changed")
            unchanged(args,root)
    v3_recovery.verify_bound_writer(call,r)
    return call,root,r


def snapshot(scope,call,r,versions,capture=None):
    settings = standard_config.read(call,r,scope["view"])
    rows,source,functions = inventory(call,scope["target"],versions,capture=capture)
    if capture is not None:
        # Keep the exact inputs to the projection local to this observation.
        capture["projectionInputs"]=(settings,functions)
    if capture is not None and capture.get("allow"):
        import worker_services
        capture["fields"] = worker_services.describe(call,r,capture["allow"])
    return rows,dict(functions=source,revision=settings["revision"],projection=digest([settings,functions]))


def projection(scope,versions,capture=None,*,inventory_only=False):
    with project(scope,inventory_only=inventory_only) as (_,call,_,r):
        rows,state = snapshot(scope,call,r,versions,capture)
        if scope.get("tenant"):
            import worker_services
            need(digest(worker_services.tenant(call,r))==scope["tenant"],"Realtime tenant revision changed")
        need(state["functions"]==scope["functions"] and state["revision"]==scope["revision"],
             "source or revision changed")
        return rows,state["projection"]


def observe(scope,versions,capture=None,*,inventory_only=False):
    rows,proof = projection(scope,versions,capture,inventory_only=inventory_only)
    need(proof==scope["projection"],"registered configuration or Functions release changed")
    return rows


def handle(files,pin,conn):
    pid,uid,_ = struct.unpack("3i",conn.getsockopt(socket.SOL_SOCKET,socket.SO_PEERCRED,12))
    fd = files.lock(False)
    try:
        scope = files.read_scope(pin)
        caller = manager_peer(scope,(pid,uid))
        event = files.access(pin)
        if event["action"]=="install" and absent(files.home/"ready"):
            need(trusted(files.socket.with_suffix(".enrolling"),private=True).read_text()==pin,
                 "incomplete Worker enrollment")
        else:
            files.confirmed(pin)
        files.verify_files(scope)
        current = worker_ledger.active(files,scope) if event["permissions"] else scope
        capture = dict(allow=event.get("allow"))
        rows = observe(current,event["action"] in ("versions","grant"),capture,inventory_only=True) if event["permissions"] else []
        need(files.access(pin)==event and files.read_scope(pin)==scope and
             manager_peer(scope,(pid,uid))==caller,"Worker or peer changed during read")
        account = pwd.getpwnam(files.user)
        need(account.pw_uid>0 and account.pw_gid>0 and account.pw_uid!=uid,"unsafe Worker identity")
        snapshot = dict(binding=scope["binding"],revision=event["revision"],access=event["action"],
                        permissions=event["permissions"],functions=rows)
        if event["action"]=="grant":
            check_gateway(event)
            need(files.confirmed(pin)["active"]["services"][units.MANAGER]==caller[2],
                 "unregistered writer activation")
            settings = capture["settings"]
            snapshot["change"] = dict(head=current["head"],revision=current["revision"],
                                       values=limits.limits(settings["values"]),
                                       previous=sorted(settings["previous"]))
            head = snapshot["change"]
            head.update(capture.get("fields",{}))
            allow = set(event["allow"])
            if allow.intersection({"enableDispatcher","restoreDispatcher","logs","setVariable","removeVariable","rollbackVariable"}):
                head["managed"] = capture["managed"]
            if allow.intersection({"setVariable","removeVariable","rollbackVariable"}):
                head["variables"] = sorted(capture["variables"])
            if "rollbackVariable" in allow:
                head["variableHistory"] = sorted(capture["archive"]["variables"])
            if allow.intersection({"restore","deploy"}):
                head["deleted"] = sorted(capture["archive"]["deleted"])
            if current.get("first") and "undoFirstDeploy" in event["allow"]:
                snapshot["change"]["undoFirst"] = current["first"]["name"]
            if event.get("budget"):
                snapshot["change"]["budget"] = event["budget"]
        # The socket is stdout (duplex). stdin is a private pipe containing only
        # sanitized metadata. Explicit IDs and an empty group list drop privileges.
        subprocess.run(["/usr/bin/python3","-IB",str(HERE/"worker_guard.py"),"respond"],
                       input=encode(snapshot),stdout=conn,stderr=subprocess.DEVNULL,timeout=6,check=True,
                       user=account.pw_uid,group=account.pw_gid,extra_groups=(),close_fds=True,
                       env={"PATH":"/usr/bin:/bin"},cwd="/")
    finally:
        os.close(fd)


def respond():
    need(os.geteuid()>0 and os.getegid()>0 and not os.getgroups(),"Worker privilege drop failed")
    data = decode(sys.stdin.buffer.read(32768))
    with socket.socket(fileno=1) as conn:
        conn.settimeout(3)
        with conn.makefile("rb") as reader:
            request = decode(reader.readline(2048))
        conn.sendall(encode(reply(data,request))+b"\n")


if __name__=="__main__":
    try:
        if sys.argv[1:]==["respond"]:
            respond()
        else:
            op,pin = sys.argv[1:]
            need(os.geteuid()==0 and re.fullmatch("[a-f0-9]{64}",pin),"unverified Worker guard")
            with socket.socket(fileno=0) as conn:
                handle(Files(op),pin,conn)
    except Exception:
        sys.exit("Worker inspection blocked")

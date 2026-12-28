"""Dedicated control-service boundaries inside the existing Installer release lease.

The guard listener is never stopped. Its accepted-connection count is frozen
while the server is down. Only the socket-activated template changes.
"""
import hmac
import os
from pathlib import Path
import re
import stat
import time

from installer_host import Stop, absent, decode, digest, encode, need, publish, sha, trusted
import installer_units as units


class NotStarted(Stop):
    """The original inactive state is still present after a rejected start."""


def signed(host, record):
    return encode(dict(record=record,mac=host.mac(record)))


def read(host, path):
    raw = trusted(path,private=True).read_bytes()
    value = decode(raw)["record"]
    need(hmac.compare_digest(signed(host,value),raw),"invalid control service checkpoint")
    return value


def endorsement(host, base, peer, receipt):
    # Also used on rollback into a legacy scope. Its original signed receipt
    # and grant must remain byte-identical even though both PIDs are new.
    record = dict(purpose="project-control-activation-v1",binding=host.binding,
                  activation=digest(base),peer=peer,receipt=receipt)
    return signed(host,record)


def activation(host, files, scope, base, peer, receipt):
    signature = endorsement(host,base,peer,receipt)
    if "projectControl" not in scope:
        # Old kit verifiers compare all activation.json fields. Keep the
        # rollback endorsement detached so the prior verifier still works.
        need(receipt["name"]=="rollback.json","missing unified control scope")
        publish(files.home/("control-rollback-"+digest(base)+".json"),signature)
        return base
    return dict(base,controlActivation=decode(signature))


def verify_activation(host, files, scope, value, service, *, online=False):
    base = dict(active=value["active"],scope=digest(scope),identity=host.journal["identity"])
    if "projectControl" not in scope:
        need(value==base,"unexpected legacy activation fields")
        if not service.layout.root:
            return
        path = files.home/("control-rollback-"+digest(base)+".json")
        if absent(path):
            name = service.layout.servers
            need(base["active"]["services"][name]==host.journal["active"]["services"][name],
                 "legacy project server no longer matches the original Installer")
            return
        proof = read(host,path)
        need(proof["receipt"]["name"]=="rollback.json","unexpected legacy control receipt")
    else:
        need("controlActivation" in value and value==dict(base,controlActivation=value["controlActivation"]),
             "missing signed control activation")
        proof = value["controlActivation"]["record"]
        need(hmac.compare_digest(encode(value["controlActivation"]),signed(host,proof)),
             "invalid control activation signature")
    receipt = proof["receipt"]
    need(service.layout.root and re.fullmatch("[0-9a-f]{64}",receipt["target"]) and
         receipt["name"] in ("started.json","rollback.json") and
         hmac.compare_digest(signed(host,proof),endorsement(host,base,proof["peer"],receipt)),
         "invalid control activation signature")
    folder = trusted(files.home/("release-"+receipt["target"]),directory=True,private=True)
    doc = read(host,folder/receipt["name"])
    previous = read(host,folder/"handoff.json")
    need(sha(signed(host,doc))==receipt["sha256"] and
         proof["peer"]["invocation"]==base["active"]["services"][service.layout.servers] and
         listener(service.layout)[0]==previous["control"]["listener"] and
         (not online or live(service)==proof["peer"]),
         "control activation checkpoint changed")
    if receipt["name"]=="started.json":
        need(receipt["target"]==base["scope"] and
             doc["peer"][2]==base["active"]["services"][units.MANAGER] and
             read(host,folder/"control-started.json")["peer"]==proof["peer"],
             "different control or Manager activation")
    else:
        need(doc["activation"]==base and doc["control"]==proof["peer"] and
             previous["previous"]==scope and previous["binding"]==host.binding and
             previous["target"]==receipt["target"] and doc["handoff"]==sha(signed(host,previous)) and
             set(folder.iterdir())=={folder/"rollback.json",*(folder/n for n in doc["checkpoints"])} and
             all(sha(signed(host,read(host,folder/name)))==pin for name,pin in doc["checkpoints"].items()),
             "different rollback activation")


def show(unit,fields):
    data = units.system("show",unit,"--property="+fields)
    return units.unique([row.split("=",1) for row in data.splitlines()])


def listener(layout):
    units.idle_guard(layout)
    layout.check_guard_socket()
    info = layout.guard_path.lstat()
    state = show(layout.socket,"InvocationID,ActiveState,SubState,Result,NeedDaemonReload,NConnections,NAccepted,Job")
    invocation = state["InvocationID"]
    need(state["ActiveState"]=="active" and state["SubState"]=="listening" and
         state["Result"]=="success" and not state["Job"] and state["NeedDaemonReload"]=="no" and
         state["NConnections"]=="0" and int(state["NAccepted"])>=0 and
         re.fullmatch("[0-9a-f]{32}",invocation) and int(invocation,16),
         "node guard in use or listener changed")
    return [invocation,info.st_dev,info.st_ino],int(state["NAccepted"])


def state(layout):
    return show(layout.servers,"InvocationID,ActiveState,SubState,Result,Job,MainPID,NRestarts,"
                "ActiveEnterTimestampMonotonic,InactiveEnterTimestampMonotonic")


def stopped(layout,peer):
    row = state(layout)
    end = row["InactiveEnterTimestampMonotonic"]
    need(row["ActiveState"]=="inactive" and row["SubState"]=="dead" and not row["Job"] and
         row["MainPID"]=="0" and row["Result"]=="success" and
         row["ActiveEnterTimestampMonotonic"]==peer["since"] and int(end)>int(peer["since"]) and
         absent(layout.control),"ambiguous project server stop or socket")
    return end


def running(row):
    need(row["ActiveState"]=="active" and row["SubState"]=="running" and not row["Job"] and
         row["Result"]=="success" and int(row["MainPID"])>1 and int(row["ActiveEnterTimestampMonotonic"])>0
         and re.fullmatch("[a-f0-9]{32}",row["InvocationID"]) and int(row["InvocationID"],16),
         "project server not running or restart pending")


def live(service):
    layout = service.layout
    row = state(layout)
    running(row)
    proc = Path("/proc")/row["MainPID"]
    env = units.proc_env(proc)
    info = layout.control.lstat()
    uid = proc.stat().st_uid
    # systemd removes RuntimeDirectory on stop. Never let it take an
    # unexpected file with it, even if the public status is idle.
    need(set(layout.control.parent.iterdir())=={layout.control},"unexpected project runtime files")
    need(os.path.samefile(proc/"exe","/usr/bin/python3") and env["INVOCATION_ID"]==row["InvocationID"] and
         service.join_env.items() <= env.items() and uid==service.layout.local.stat().st_uid==info.st_uid>0
         and layout.control.resolve(strict=True)==layout.control and stat.S_ISSOCK(info.st_mode) and
         stat.S_IMODE(info.st_mode)==0o660 and info.st_gid==service.gid and state(layout)==row,
         "unexpected project server process, credentials or socket")
    return dict(invocation=row["InvocationID"],pid=row["MainPID"],uid=uid,
                since=row["ActiveEnterTimestampMonotonic"],restarts=row["NRestarts"],
                socket=[info.st_dev,info.st_ino])


class Transition:
    def __init__(self, source, target, activation, *, resume=None):
        self.layout = layout = source.layout
        self.name = layout.servers
        self.host = source.host
        self.records = activation["active"]["records"]
        identity,_ = listener(layout)
        original = live(source) if resume is None else resume["original"]
        need(layout==target.layout and layout.root and target.control and
             original["invocation"]==activation["active"]["services"][self.name] and
             ("controlActivation" not in activation or
              original==activation["controlActivation"]["record"]["peer"]),
             "project server differs from signed activation")
        self.proof = dict(unit=self.name,guard=layout.guard,socket=layout.socket,listener=identity,
                          original=original,previous=source.control,target=target.control)
        need(resume is None or self.proof==resume,"control handoff or guard identity changed")
        self.peer = original
        self.pause = None

    def services(self, expected):
        return dict(expected,**{self.name:self.peer["invocation"] if self.peer else None})

    def check(self, service):
        identity,count = listener(self.layout)
        need(identity==self.proof["listener"] and service.local_records()==self.records,
             "node guard or membership records changed")
        if self.peer:
            need(live(service)==self.peer,"unregistered project server invocation")
        else:
            need(self.pause and stopped(self.layout,self.pause["peer"])==self.pause["end"] and
                 self.pause["accepted"]==count,"project server or guard changed while stopped")
        return count

    def stop(self, service):
        count = self.check(service)
        need(self.peer is not None,"project server already stopped")
        units.system("stop",self.name)
        self.pause = dict(peer=self.peer,end=stopped(self.layout,self.peer),accepted=count)
        self.peer = None
        self.check(service)
        return self.pause

    def start(self, service):
        self.check(service)
        need(not self.peer,"project server already started")
        try:
            units.system("start",self.name)
        except Stop as error:
            self.check(service)
            raise NotStarted("project server start rejected") from error
        row = state(self.layout)
        running(row)
        need(row["NRestarts"]=="0" and row["InvocationID"] not in
             (self.pause["peer"]["invocation"],self.proof["original"]["invocation"]) and
             row["InactiveEnterTimestampMonotonic"]==self.pause["end"] and
             int(row["ActiveEnterTimestampMonotonic"])>int(self.pause["end"]),
             "ambiguous project server launch")
        deadline = time.monotonic()+12
        while absent(self.layout.control) or stat.S_IMODE(self.layout.control.lstat().st_mode)==0o700:
            need(state(self.layout)==row and time.monotonic()<deadline,"project server did not bind its socket")
            time.sleep(0.05)
        self.peer = live(service)
        need(state(self.layout)==row and self.check(service)==self.pause["accepted"],
             "project server or guard changed during launch")
        return self.peer

    def probe(self, service):
        count = self.check(service)
        service.status(True)
        # Four guarded status calls and two for the configuration projection.
        need(self.check(service)==count+6,"unexpected node guard request before Manager launch")

    def load(self, folder, evidence, switched):
        down,up = folder/"control-stopped.json",folder/"control-started.json"
        if absent(down):
            need(not switched,"no authenticated project server stop")
            return
        pause = read(self.host,down)
        need(pause["stopped"]==sha(evidence[folder/"stopped.json"]) and
             pause["state"]["peer"]==self.proof["original"],"unrelated project server stop")
        evidence[down] = signed(self.host,pause)
        self.pause,self.peer = pause["state"],None
        if not absent(up):
            launch = read(self.host,up)
            need(switched and launch["stopped"]==sha(evidence[down]) and
                 launch["peer"]["invocation"]!=self.proof["original"]["invocation"],
                 "unrelated project server launch")
            evidence[up] = signed(self.host,launch)
            self.peer = launch["peer"]

"""Rotate a protocol-2 Manager and its local executors without replaying a grant."""
import copy
import hmac
import os
import time
from types import SimpleNamespace

import installer_recovery as recovery
import installer_standard as standard
import installer_units as units
import installer_upgrade as upgrade
import installer_worker as worker
from installer_host import (Host, absent, decode, digest, encode, file_sha, need, publish,
                            sha, sync_dir, trusted, verify_kit)
import worker_executor
import worker_guard as guard
import worker_ledger as ledger


def check_point(target, cfg, state, *, fresh):
    """The old Installer receipt stays bound to its original, separately checked point."""
    subject = SimpleNamespace(kind="standard",target=target,cfg={"recovery":cfg})
    now = time.time()
    report = recovery.receipt(subject,now,fresh)
    proof = recovery.joint(subject,report,now,fresh,
                           dict(system=target["system"],functionsSHA256=state["functions"]))
    need(report.get("docker",{}).get("evidence",{}).get("assetsSHA256")==state["assets"],
         "drill does not attest the exact active configuration, credentials and rollback sources")
    return proof


def verify_handoff(host,files,scope):
    pin = digest(scope)
    folder = trusted(files.home/("release-"+pin),directory=True,private=True)
    doc = decode(trusted(folder/"handoff.json",private=True).read_bytes())
    proof = doc["record"]
    entry = scope["handoffs"][-1]
    need(hmac.compare_digest(doc["mac"],host.mac(proof)) and proof["target"]==pin and
         proof["binding"]==host.binding and digest(proof["previous"])==entry["scope"] and
         digest(proof["activation"])==entry["activation"] and
         proof["previous"].get("handoffs",[])==scope["handoffs"][:-1] and
         ledger.pins(proof["previous"])==ledger.pins(scope) and
         proof["previous"]["target"]==host.target and
         proof["issuer"]==sha(ledger.key(files)), "unverified predecessor or Worker issuer")
    need(check_point(host.target,entry["recovery"],entry["state"],fresh=False)==entry["proof"],
         "Worker recovery baseline changed")


def inspect_release(host,files,manifest,pin):
    scope = files.read_scope(pin)
    event = files.access(pin)
    activation = files.confirmed(pin)
    need(scope["manifest"]==manifest and scope["protocol"]==2 and scope["realtimeRecovery"]==1
         and scope["source"]==host.binding and scope["target"]==host.target and
         activation["identity"]==host.journal["identity"] and event["action"]=="grant" and
         file_sha(trusted(files.home/"installer-original.json",private=True))==scope["receipt"],
         "unrecognized active Worker or original receipt")
    files.verify_files(scope)
    guard.check_inputs(scope)
    guard.check_gateway(event)
    caller = guard.manager_peer(scope)
    need(caller[2]==activation["active"]["services"][units.MANAGER] and
         absent(files.socket.with_suffix(".enrolling")),"unexpected activation or enrollment")
    log = ledger.Ledger(files,scope)
    current = ledger.active(files,scope)
    service = standard.Standard(host,inventory_kit=files.kit)
    before,runtime = worker.check_ready(host,service,current=current)
    expected = worker.make_scope(files,host,standard.Standard(host),service,scope["baseRuntime"],manifest)
    expected["projection"] = scope["projection"]
    if scope.get("handoffs"):
        verify_handoff(host,files,scope)
        expected["handoffs"] = scope["handoffs"]
    need(scope==expected and before==activation["active"] and log.current==ledger.pins(current)
         and log.head==current["head"],"Worker definition, invocation or release changed")
    # Recheck all previously authorized actions against their ORIGINAL budget.
    writer = worker_executor.check_grant(scope,current,event["budget"],event["allow"],sources=log.sources)
    need(guard.manager_peer(scope)==caller and files.read_scope(pin)==scope and
         files.access(pin)==event and files.confirmed(pin)==activation and service.describe()==before,
         "Worker changed during inspection")
    return scope,event,activation,service,log,runtime,writer


def private_swap(path,expected,replacement):
    staged = path.with_name(path.name+".pending")
    need(trusted(path,private=True).read_bytes()==expected,"Worker state changed")
    publish(staged,replacement)
    need(trusted(path,private=True).read_bytes()==expected and
         trusted(staged,private=True).read_bytes()==replacement,"Worker staging conflict")
    upgrade.atomic_swap(path,staged)
    sync_dir(path.parent)
    need(trusted(path,private=True).read_bytes()==replacement and
         trusted(staged,private=True).read_bytes()==expected,"unexpected Worker exchange")
    units.remove(staged,expected)


def definitions(files,scope,service):
    result = {worker.SYSTEM/name:data for name,data in files.definitions(scope).items()}
    result[service.services[units.MANAGER].path] = worker.override(service)
    return result


def inactive(files,scope):
    need(all(units.prop(name,"NConnections")=="0" for name in files.listeners(scope))
         and units.prop(files.recovery+".service","ActiveState") in ("inactive","failed"),
         "Worker connection or recovery in progress")


def handoff(host,old,new,args):
    scope,event,activation,source,log,runtime,writer = inspect_release(
        host,old,args.current_manifest,args.current_scope)
    raw = trusted(args.recovery_profile,private=True).read_bytes()
    need(sha(raw)==args.recovery_sha256,"unapproved recovery profile")
    cfg = decode(raw)
    seal = check_point(host.target,cfg,log.current,fresh=True)
    entry = dict(scope=args.current_scope,activation=digest(activation),revision=event["revision"],
                 grant=digest(event),sequence=log.sequence,head=log.head,state=log.current,
                 recovery=cfg,proof=seal)
    target = standard.Standard(host,inventory_kit=new.kit)
    successor = worker.make_scope(new,host,standard.Standard(host),target,scope["baseRuntime"],args.manifest)
    successor.update(projection=scope["projection"],handoffs=[*scope.get("handoffs",[]),entry])
    pin = digest(successor)
    future = ledger.Ledger(new,successor)
    need(future.current==log.current and future.head==pin and future.sources==log.sources
         and future.tenant==log.tenant and future.realtime==log.realtime,
         "cannot preserve signed runtime history")
    before = activation["active"]
    folder = new.home/("release-"+pin)
    prior = definitions(old,scope,source)
    desired = definitions(new,successor,target)
    need(prior.keys()==desired.keys() and absent(folder) and
         all(prior[worker.SYSTEM/n]==desired[worker.SYSTEM/n] for n in old.listeners(scope)+old.timers(scope)),
         "unexpected listener, timer or existing handoff")
    paths = [path for path in prior if prior[path]!=desired[path]]
    need(all(absent(p.with_suffix(".inventory-pending")) for p in paths) and
         all(absent(new.home/(name+".pending")) for name in ("scope.json","activation.json","ready")),
         "existing handoff staging files")
    proof = dict(binding=host.binding,previous=scope,activation=activation,target=pin,
                 issuer=sha(log.secret),writer=writer,
                 units={str(p):[sha(prior[p]),sha(desired[p])] for p in paths})
    # Verify that the target binary reads the same catalog BEFORE stopping anything.
    candidate = copy.copy(host)
    candidate.kit = new.kit
    def inspect_catalog(db):
        report = candidate.inspect(db,target.env,68)
        need(report==host.inspect(db,source.env,68) and
             digest([upgrade.equivalent(report),scope["baseRuntime"]])==host.journal["identity"],
             "candidate catalog or credential mismatch")
        return report
    inspect_catalog(source.db)
    inactive(old,scope)
    approval = upgrade.token(proof,int(time.time()),args.approve)
    result = dict(worker.result(old,event),action="upgrade",currentScope=args.current_scope,
                  scope=pin,configurationRevision=runtime["revision"],proof=seal,
                  synchronous=runtime["synchronous"],automatic=runtime["automatic"])
    if not args.approve:
        return dict(result,approval=approval,expires=int(approval[:10])+600)

    def recheck():
        need(host.read()==host.journal and old.read_scope(args.current_scope)==scope and
             old.access(args.current_scope)==event and old.confirmed(args.current_scope)==activation
             and ledger.Ledger(old,scope).head==log.head and ledger.key(old)==log.secret
             and file_sha(trusted(args.recovery_profile,private=True))==args.recovery_sha256,
             "release or recovery inputs changed")
        guard.check_gateway(event)
        guard.check_inputs(scope)
        old.verify_files(scope)
        inactive(old,scope)
        units.idle_guard(source.layout)

    host.check_inputs()
    for kit,checksum in ((host.kit,host.manifest),(old.kit,args.current_manifest),(new.kit,args.manifest)):
        verify_kit(kit,checksum)
    for directory in {p.parent for p in paths}|{new.home}:
        upgrade.check_exchange(directory)
    recheck()
    need(source.describe()==before and guard.manager_peer(scope)[2]==before["services"][units.MANAGER],
         "Manager changed before handoff")
    folder.mkdir(mode=0o700)
    sync_dir(new.home)
    publish(folder/"handoff.json",encode(dict(record=proof,mac=host.mac(proof))))
    units.system("stop",units.MANAGER)
    stopped = dict(before["services"],**{units.MANAGER:None})
    with upgrade.stopped(source.db):
        need(source.snapshot(True,source.names[1:])==stopped and source.local_records()==before["records"],
             "concurrent cluster operation")
        with upgrade.cold_copy(source.db) as db:
            need(source.runtime(inspect_catalog(db))==runtime,"runtime changed during Manager stop")
        recheck()
        need(source.snapshot(True,source.names[1:])==stopped,"unexpected service activation")
        for path in paths:
            worker.exchange(path,prior[path],desired[path])
        units.system("daemon-reload")
        need(target.snapshot(True,target.names[1:])==stopped,"unexpected candidate unit")
        new.verify_files(successor)
        guard.check_inputs(successor)
    units.system("start",units.MANAGER)
    active,actual = worker.check_ready(host,target,current=ledger.active(new,successor))
    need(active==dict(before,services=dict(stopped,**{units.MANAGER:active["services"][units.MANAGER]}))
         and active!=before and actual==runtime and target.describe()==active and
         guard.manager_peer(successor)[2]==active["services"][units.MANAGER],
         "unexpected service, topology or runtime after handoff")
    # No process can use the old grants with the new binary before these checks.
    guard.observe(ledger.active(new,successor),True)
    guard.check_gateway(event)
    new.verify_files(successor)
    verify_handoff(host,new,successor)
    need(ledger.Ledger(new,successor).head==pin and old.access(args.current_scope)==event
         and target.describe()==active,"concurrent grant or activation")
    private_swap(new.scope,encode(scope),encode(successor))
    private_swap(new.home/"activation.json",encode(activation),
                 encode(dict(active=active,scope=pin,identity=host.journal["identity"])))
    private_swap(new.home/"ready",args.current_scope.encode(),pin.encode())
    need(new.read_scope(pin)==successor and new.access(pin)==event and
         new.confirmed(pin)["active"]==active and guard.manager_peer(successor)[2]==active["services"][units.MANAGER],
         "handoff not confirmed")
    return dict(result,verified=True,newRecoveryRequired=False)


def run(args):
    need(all((args.current_kit,args.current_manifest,args.current_scope,args.installed_kit,
              args.installed_manifest,args.profile,args.recovery_profile,args.recovery_sha256))
         and args.current_kit!=worker.KIT,"supply distinct verified releases, scope and recovery evidence")
    need(verify_kit(args.current_kit,args.current_manifest).get("realtimeRecovery")==1 and
         verify_kit(worker.KIT,args.manifest).get("workerRelease")==1,
         "missing controlled Worker, timer or release verifier")
    host = Host(args.installed_kit,args.installed_manifest,args.profile)
    host.journal = host.read()
    need(host.kind=="standard" and host.target["identity"]["operation"]==args.operation,
         "wrong project for Worker upgrade")
    new = guard.Files(args.operation)
    old = guard.Files(args.operation,kit=args.current_kit)
    fd = old.lock(True)
    try:
        return handoff(host,old,new,args)
    finally:
        os.close(fd)

"""Rotate a protocol-2 Manager, project controls and executors without replaying a grant."""
import copy
import hmac
import os
from pathlib import Path
import re
import time
from types import SimpleNamespace

import installer_recovery as recovery
import installer_control as controls
import installer_standard as standard
import installer_units as units
import installer_upgrade as upgrade
import installer_worker as worker
from installer_host import (Host, Stop, absent, command, decode, digest, encode, file_sha, need, publish,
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


def carry_witness(scope,handoffs):
    # A signed upgrade can add exactly one voter, never change it again.
    changes = [h["witness"] for h in handoffs if "witness" in h]
    if not changes:
        return
    proof, = changes
    need(scope["journal"]==proof["origin"] and not scope["baseRuntime"]["automatic"]
         and proof["journal"]!=proof["origin"],"unexpected witness handoff chain")
    scope.update(witness=proof,journal=proof["journal"])


def witness_transition(service,scope,activation,uid,*,require_pair=False):
    """The only accepted join delta is one named witness and first controller arm."""
    import project_starter
    import checkpoint
    need("projectControl" in scope and not scope.get("witness") and
         scope["baseRuntime"]["automatic"] is False and scope["journal"]==scope["baseRuntime"]["journal"]
         and re.fullmatch(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}",uid),
         "expected an unmodified pair and explicit witness UID")
    path = project_starter._state(service.args)
    with checkpoint.runtime_preview(path) as lease:
        root = lease.read()
        r = root["evolution"]["ha"]
        node = r["identity"]["witness"]
        need(node and node["uid"]==uid and standard.pair_origin(root)==scope["journal"],
             "witness or predecessor journal changed")
        import installer_trust
        installer_trust.verify_transition(service,scope,activation,root,node,required=require_pair)
        call,nodes,_ = standard.cluster_join._cluster(service.args)
        standard.member_check(root,r,scope["target"],nodes)
        health = standard.project_health.sample(service.args,call,root)
        pin = standard.topology_pin(call,root,r,health,lease)
        old = scope["baseRuntime"]["records"]
        records = dict(old,**{"join.json":digest(dict(phase="joined",node=node))})
        need(activation["active"]["records"] in (old,records) and service.local_records()==records
             and standard.stable_snapshot(root,lease.read()),"unrelated service or join record change")
        return dict(node=node,origin=scope["journal"],journal=pin,records=records)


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
    if "fence" in proof:
        # The first release format had only handoff.json. New receipts also
        # authenticate the stopped catalog and the first candidate invocation.
        start = decode(trusted(folder/"started.json",private=True).read_bytes())
        stop = decode(trusted(folder/"stopped.json",private=True).read_bytes())
        need(stop["record"]["handoff"]==digest(doc) and start["record"]["stopped"]==digest(stop),
             "unrelated service checkpoints")
        evidence = {folder/"handoff.json":signed(host,proof),
                           folder/"stopped.json":signed(host,stop["record"]),
                           folder/"started.json":signed(host,start["record"])}
        if "control" in proof:
            control = proof["control"]
            pause = controls.read(host,folder/"control-stopped.json")
            launch = controls.read(host,folder/"control-started.json")
            evidence[folder/"control-stopped.json"] = signed(host,pause)
            evidence[folder/"control-started.json"] = signed(host,launch)
            need(control["target"]==scope["projectControl"] and
                 control["previous"]==proof["previous"].get("projectControl") and
                 control["original"]["invocation"]==proof["activation"]["active"]["services"][control["unit"]]
                 and pause["state"]["peer"]==control["original"] and pause["stopped"]==digest(stop) and
                 launch["stopped"]==sha(evidence[folder/"control-stopped.json"]) and
                 launch["peer"]["invocation"]!=control["original"]["invocation"] and
                 start["record"]["control"]==sha(evidence[folder/"control-started.json"]),
                 "unrelated control service checkpoints")
        checkpoint(folder,evidence)
    need(("control" in proof)==("projectControl" in scope) and
         ("projectControl" not in scope or "fence" in proof),"missing control service handoff")
    need(check_point(host.target,entry["recovery"],entry["state"],fresh=False)==entry["proof"],
         "Worker recovery baseline changed")


def registered(host,files,manifest,pin):
    scope = files.read_scope(pin)
    event = files.access(pin)
    activation = files.confirmed(pin)
    need(scope["manifest"]==manifest and scope["protocol"]==2 and scope["realtimeRecovery"]==1
         and scope["source"]==host.binding and scope["target"]==host.target and
         activation["identity"]==host.journal["identity"] and event["action"]=="grant" and
         file_sha(trusted(files.home/"installer-original.json",private=True))==scope["receipt"],
         "unrecognized active Worker or original receipt")
    need(absent(files.socket.with_suffix(".enrolling")),"unexpected Worker enrollment")
    log = ledger.Ledger(files,scope)
    current = ledger.active(files,scope)
    service = worker.registered_service(host,files,scope)
    controls.verify_activation(host,files,scope,activation,service)
    expected = worker.make_scope(files,host,standard.Standard(host),service,scope["baseRuntime"],manifest)
    expected["projection"] = scope["projection"]
    if scope.get("handoffs"):
        verify_handoff(host,files,scope)
        expected["handoffs"] = scope["handoffs"]
        carry_witness(expected,scope["handoffs"])
    need(scope==expected and log.current==ledger.pins(current) and log.head==current["head"],
         "Worker definition or release changed")
    return scope,event,activation,service,log,current


def verify_repin(files,previous,pin,prior,desired):
    expected = {worker.SYSTEM/name for name in
                (files.service,files.writer+"@.service",files.recovery+".service")}
    need(prior.keys()==desired.keys() and {p for p in prior if prior[p]!=desired[p]}==expected and
         all(prior[p].count(previous.encode())==1 and
             prior[p].replace(previous.encode(),pin.encode())==desired[p] for p in expected),
         "unexpected service changes during witness handoff")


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
    result.update(worker.overrides(service))
    return result


def show(name,fields):
    raw = units.system("show",name,"--property="+fields)
    return units.unique([row.split("=",1) for row in raw.splitlines()])


def listeners(files,scope):
    snapshot = {}
    for name in files.listeners(scope):
        state = show(name,"InvocationID,NAccepted,NConnections,ActiveState,SubState,Result,Job")
        need(state["ActiveState"]=="active" and state["SubState"]=="listening" and
             state["Result"]=="success" and not state["Job"] and state["NConnections"]=="0" and
             re.fullmatch("[0-9a-f]{32}",state["InvocationID"]) and int(state["InvocationID"],16) and
             int(state["NAccepted"])>=0,"Worker connection or listener change in progress")
        snapshot[name] = [state["InvocationID"],state["NAccepted"]]
    return snapshot


def inactive(files,scope,locked_at):
    # The exclusive Worker lock is held throughout. Older oneshots may still
    # be importing Python before their non-blocking flock fails. Never wait
    # for a socket request, another invocation or a persistent recovery job.
    before = listeners(files,scope)
    deadline = time.monotonic()+4
    invocation = None
    while True:
        state = show(files.recovery+".service","ActiveState,SubState,MainPID,InvocationID,Job,"
                     "Result,ExecMainStatus,ExecMainStartTimestampMonotonic")
        current = state["InvocationID"]
        need(invocation is None or invocation==current,"Realtime recovery invocation changed")
        if state["ActiveState"] in ("inactive","failed"):
            # Old kits report a nonblocking lock miss as exit 1. A killed
            # process, timeout, or queued restart is not a lock miss.
            outcome = (state["ActiveState"],state["Result"],state["ExecMainStatus"])
            need(state["MainPID"]=="0" and not state["Job"] and
                 (outcome==("inactive","success","0") or
                  (outcome==("failed","exit-code","1") and
                   int(state["ExecMainStartTimestampMonotonic"])>=locked_at)),
                 "pending or abnormal Realtime operation")
            break
        need(state["ActiveState"]=="activating" and state["SubState"]=="start" and
             re.fullmatch("[0-9a-f]{32}",current) and int(current,16) and time.monotonic()<deadline,
             "Realtime recovery did not exit")
        invocation = current
        time.sleep(0.1)
    need(listeners(files,scope)==before,"Worker listener changed during inspection")
    return before


def wait_for_tick(files,scope,expected,locked_at):
    name = files.recovery+".service"
    deadline = locked_at/1e6+75
    while True:
        state = show(name,"ActiveState,Result,ExecMainStatus,ExecMainStartTimestampMonotonic")
        if int(state["ExecMainStartTimestampMonotonic"])>=locked_at:
            break
        need((state["ActiveState"],state["Result"],state["ExecMainStatus"]) in
             (("inactive","success","0"),("failed","exit-code","1")) and
             time.monotonic()<deadline and listeners(files,scope)==expected,
             "missing fresh Realtime check under the release lock")
        time.sleep(1)
    need(inactive(files,scope,locked_at)==expected and units.prop(name,"Result")=="success",
         "Realtime did not defer under the release lock")


def boot_id():
    return Path("/proc/sys/kernel/random/boot_id").read_text().strip()


def manager_state():
    return show(units.MANAGER,"ActiveState,SubState,Result,MainPID,Job,InvocationID,"
                "ActiveEnterTimestampMonotonic,InactiveEnterTimestampMonotonic")


def launched_peer(scope):
    # Type=simple acknowledges fork before execve and the DynamicUser
    # transition. Wait only for the same systemd child, never retry a peer
    # mismatch or accept an intervening executable, PID or invocation.
    first = manager_state()
    pid = first["MainPID"]
    need(first["ActiveState"]=="active" and first["SubState"]=="running" and
         first["Result"]=="success" and int(pid)>1 and not first["Job"] and
         re.fullmatch("[a-f0-9]{32}",first["InvocationID"]),"missing Manager launch")
    proc = Path("/proc")/pid
    executable = trusted(Path(scope["kit"])/"bin/manager")
    deadline = time.monotonic()+4
    while True:
        actual = (proc/"exe").stat()
        if os.path.samestat(actual,executable.stat()):
            break
        executor = Path("/usr/lib/systemd/systemd-executor")
        need((os.path.samestat(actual,Path("/proc/1/exe").stat()) or
              (executor.is_file() and os.path.samestat(actual,trusted(executor).stat()))) and
             manager_state()==first and time.monotonic()<deadline,"unexpected Manager launcher")
        time.sleep(0.05)
    peer = guard.manager_peer(scope)
    need(peer[0]==pid and peer[2]==first["InvocationID"] and manager_state()==first,
         "Manager changed during launch")
    return peer


def launch_evidence(fence,stamp,original,peer,db):
    """Recover the short window after exec but before signing started.json.

    Require the registered stop and the sole systemd start to be adjacent
    completed jobs in this boot. Never infer ownership from readiness.
    """
    state = manager_state()
    details = show(units.MANAGER,"ExecMainPID,ExecMainStartTimestampMonotonic,NRestarts")
    info = upgrade.safe_db(db)
    end = int(stamp["stopped"])
    start = int(details["ExecMainStartTimestampMonotonic"])
    active = int(state["ActiveEnterTimestampMonotonic"])
    boot = boot_id()
    need(boot==fence["boot"] and stamp["volume"]==[info.st_dev,info.st_ino] and
         state["ActiveState"]=="active" and state["SubState"]=="running" and not state["Job"] and
         state["Result"]=="success" and details["NRestarts"]=="0" and
         state["InvocationID"]==peer[2]!=original and details["ExecMainPID"]==peer[0]==state["MainPID"]
         and state["InactiveEnterTimestampMonotonic"]==stamp["stopped"] and
         int(fence["started"])<end<start<=active,"different Manager start or stopped catalog")
    # Timestamps restrict the query. Only the boot ID and monotonic times
    # from the trusted journal are used to authenticate the event sequence.
    epoch = time.time()-time.monotonic()
    data = command(["journalctl","--no-pager","--boot="+boot.replace("-",""),"-o","json",
                    "--since=@"+str(int(epoch+end/1e6)-2),"--until=@"+str(int(epoch+active/1e6)+3),
                    "_PID=1","_UID=0","_COMM=systemd","UNIT="+units.MANAGER,
                    "--output-fields=_PID,_UID,_COMM,_BOOT_ID,UNIT,JOB_TYPE,JOB_RESULT,JOB_ID,INVOCATION_ID"],
                   "Manager start journal",timeout=15)
    jobs = []
    for raw in data.splitlines():
        row = decode(raw)
        need(row["_BOOT_ID"]==boot.replace("-","") and row["_PID"]=="1" and row["_UID"]=="0" and
             row["_COMM"]=="systemd" and row["UNIT"]==units.MANAGER and
             row["INVOCATION_ID"] in (original,peer[2]),"foreign Manager journal event")
        if "JOB_RESULT" in row:
            need(row["JOB_RESULT"]=="done","unsuccessful Manager job")
            jobs.append([row["JOB_TYPE"],row["INVOCATION_ID"],int(row["__MONOTONIC_TIMESTAMP"]),row["JOB_ID"]])
    need(len(jobs)==2 and jobs[0][:2]==["stop",original] and jobs[1][:2]==["start",peer[2]] and
         jobs[0][3]!=jobs[1][3] and end<=jobs[0][2]<start and active<=jobs[1][2]<=active+1_000_000
         and manager_state()==state,"missing or ambiguous systemd launch history")
    return dict(boot=boot,manager=state,execution=details,jobs=jobs,peer=list(peer))


def stopped_state(fence):
    state = manager_state()
    need(state["ActiveState"]=="inactive" and state["SubState"]=="dead" and
         state["MainPID"]=="0" and state["Result"]=="success" and not state["Job"] and
         state["ActiveEnterTimestampMonotonic"]==fence["started"] and
         int(state["InactiveEnterTimestampMonotonic"])>int(fence["started"]),
         "Manager stop, restart or pending job conflict")
    return state["InactiveEnterTimestampMonotonic"]


def signed(host,record):
    return encode(dict(record=record,mac=host.mac(record)))


def checkpoint(folder,expected):
    trusted(folder,directory=True,private=True)
    need(set(folder.iterdir())==set(expected) and
         all(hmac.compare_digest(trusted(path,private=True).read_bytes(),data)
             for path,data in expected.items()),"interrupted handoff evidence changed")


def handoff(host,old,new,args,*,supervised=False):
    # run() owns the exclusive lock before this timestamp. Only a legacy
    # oneshot started under that lock can be known to have lost the race.
    locked_at = time.monotonic_ns()//1000
    resume = getattr(args,"action","upgrade")=="resume-upgrade"
    attest = getattr(args,"attest_invocation",None)
    witness = None
    scope,event,activation,source,log,current = registered(host,old,args.current_manifest,args.current_scope)
    raw = trusted(args.recovery_profile,private=True).read_bytes()
    need(sha(raw)==args.recovery_sha256,"unapproved recovery profile")
    cfg = decode(raw)
    seal = check_point(host.target,cfg,log.current,fresh=True)
    entry = dict(scope=args.current_scope,activation=digest(activation),revision=event["revision"],
                 grant=digest(event),sequence=log.sequence,head=log.head,state=log.current,
                 recovery=cfg,proof=seal)
    target = standard.Standard(host,inventory_kit=new.kit)
    if target.layout.root and not getattr(args,"legacy_interruption",False):
        target.bind_control()
    need("projectControl" not in scope or target.control,"refusing a control service downgrade")
    successor = worker.make_scope(new,host,standard.Standard(host),target,scope["baseRuntime"],args.manifest)
    adoption = getattr(args,"witness_uid",None)
    same = old.kit==new.kit
    if same:
        need(adoption and args.manifest==args.current_manifest and
             source.layout.root and source.control and scope.get("projectControl")==source.control and
             "controlActivation" in activation and not scope.get("witness") and
             not scope["baseRuntime"]["automatic"] and
             encode(dict(successor,projection=scope["projection"],handoffs=scope["handoffs"]))==encode(scope),
             "same-kit transition requires an unchanged registered pair")
    if adoption:
        entry["witness"] = witness_transition(source,scope,activation,adoption,require_pair=True)
        need(entry["witness"]["node"]["uid"]==adoption,"wrong witness identity")
    successor.update(projection=scope["projection"],handoffs=[*scope.get("handoffs",[]),entry])
    carry_witness(successor,successor["handoffs"])

    def observed(binding):
        # The old on-disk scope stays invalid for writes until the signed
        # handoff commits. Only this locked verification uses the new pins.
        if adoption:
            return dict(binding,witness=entry["witness"],journal=entry["witness"]["journal"])
        return binding

    current = observed(current)
    pin = digest(successor)
    future = ledger.Ledger(new,successor)
    need(future.current==log.current and future.head==pin and future.sources==log.sources
         and future.tenant==log.tenant and future.realtime==log.realtime,
         "cannot preserve signed runtime history")
    before = activation["active"]
    if adoption:
        before = dict(before,records=entry["witness"]["records"])
    folder = new.home/("release-"+pin)
    prior = definitions(old,scope,source)
    desired = definitions(new,successor,target)
    need(prior.keys()==desired.keys() and (resume or absent(folder)) and
         all(prior[worker.SYSTEM/n]==desired[worker.SYSTEM/n] for n in old.listeners(scope)+old.timers(scope)),
         "unexpected listener, timer or existing handoff, review before resume-upgrade")
    paths = [path for path in prior if prior[path]!=desired[path]]

    if same:
        # Only the three ExecStart scope pins move. Binary paths, unit
        # hardening, permissions, control overrides and listeners stay fixed.
        verify_repin(old,args.current_scope,pin,prior,desired)
    def clean():
        need(all(absent(p.with_suffix(".inventory-pending")) for p in prior) and
             all(absent(new.home/(name+".pending")) for name in ("scope.json","activation.json","ready")),
             "existing handoff staging files")
    clean()
    switched = resume and all(trusted(p).read_bytes()==desired[p] for p in paths)
    files,bound,service = (new,successor,target) if switched else (old,scope,source)
    units_before = desired if switched else prior
    need(paths and all(trusted(p).read_bytes()==units_before[p] for p in prior),
         "mixed or changed Worker service definitions")
    stopped = dict(before["services"],**{units.MANAGER:None})
    runtime = worker.registered_runtime(host,current)
    need(runtime["configuration"]=="read-only" and not runtime["workerLimits"] and
         before["source"]==source.base and before["candidate"],"unrecognized original runtime")
    worker.check_launch(host,source)
    files.verify_files(bound)
    guard.check_gateway(event)
    guard.check_inputs(bound)
    boot = boot_id()
    first = manager_state()
    online = first["ActiveState"]=="active"
    need(online or resume,"unexpected inactive Manager")
    need(not hasattr(args,"verifier_manifest") or (resume and switched and online),
         "a separate verifier may only finish an already running candidate")
    receipt = folder/"handoff.json"
    closed = folder/"stopped.json"
    started = folder/"started.json"
    control_closed = folder/"control-stopped.json"
    control_started = folder/"control-started.json"
    evidence = {}
    need(attest is None or (resume and switched and online and absent(started) and
         first["InvocationID"]==attest),"wrong interrupted Manager invocation")
    if resume:
        trusted(folder,directory=True,private=True)
        record = decode(trusted(receipt,private=True).read_bytes())
        need(hmac.compare_digest(host.mac(record["record"]),record["mac"]) and
             "fence" in record["record"],"unsigned or legacy interruption, manual review required")
        fence = record["record"]["fence"]
        need(fence["boot"]==boot and listeners(old,scope)==fence["listeners"],
             "new boot or Worker listener during interruption")
    else:
        fence = dict(boot=boot,started=first["ActiveEnterTimestampMonotonic"],listeners=None)
    control = None
    if "projectControl" in successor:
        control = controls.Transition(source,target,dict(activation,active=before),
                     resume=record["record"]["control"] if resume else None)

    def expected_services(manager=None):
        services = control.services(stopped) if control else stopped
        return dict(services,**{units.MANAGER:manager})
    if online:
        previous_peer = guard.manager_peer(bound)
        need(first["InvocationID"]==previous_peer[2] and not first["Job"] and
             (switched or previous_peer[2]==before["services"][units.MANAGER]) and
             first["Result"]=="success" and first["SubState"]=="running" and int(first["MainPID"])>1 and
             int(first["ActiveEnterTimestampMonotonic"])>0 and
             (switched or first["ActiveEnterTimestampMonotonic"]==fence["started"]),
             "unexpected Manager invocation")
    else:
        stopped_state(fence)

    def writer_check(binding):
        # Only a management upgrade preserving the signed grant and topology.
        # Witness adoption and new grants still require full rollout capacity.
        return worker_executor.check_grant(observed(binding),current,event["budget"],event["allow"],
                                           sources=log.sources,retained=not adoption and not same)

    writer = writer_check(bound)
    proof = dict(binding=host.binding,previous=scope,activation=activation,target=pin,
                 issuer=sha(log.secret),writer=writer,
                 units={str(p):[sha(prior[p]),sha(desired[p])] for p in paths})
    if control:
        proof["control"] = control.proof
    if same:
        proof["topologyOnly"] = dict(verifier=args.topology_verifier,uid=adoption)
    candidate = copy.copy(host)
    candidate.kit = new.kit

    def inspect_catalog(db):
        report = candidate.inspect(db,target.env,68)
        need(report==host.inspect(db,source.env,68) and
             digest([upgrade.equivalent(report),scope["baseRuntime"]])==host.journal["identity"],
             "candidate catalog or credential mismatch")
        return report

    def recheck(files,binding):
        worker.check_launch(host,source)
        clean()
        if evidence:
            checkpoint(folder,evidence)
        need(host.read()==host.journal and old.read_scope(args.current_scope)==scope and
             old.access(args.current_scope)==event and old.confirmed(args.current_scope)==activation
             and ledger.Ledger(old,scope).head==log.head and ledger.key(old)==log.secret
             and file_sha(trusted(old.home/"installer-original.json",private=True))==scope["receipt"]
             and file_sha(trusted(args.recovery_profile,private=True))==args.recovery_sha256
             and absent(old.socket.with_suffix(".enrolling")),"release or recovery inputs changed")
        guard.check_gateway(event)
        guard.check_inputs(binding)
        files.verify_files(binding)
        units.idle_guard(source.layout)

    def offline(service):
        if control:
            control.check(service)
        running = [] if control and not control.peer else service.names[1:]
        need(service.snapshot(True,running)==expected_services() and service.local_records()==before["records"],
             "concurrent cluster operation")
        need(inactive(old,scope,locked_at)==fence["listeners"],"Worker listener changed during handoff")

    def cold(service):
        with upgrade.cold_copy(source.db) as db:
            need(service.runtime(inspect_catalog(db))==runtime,"runtime changed during Manager stop")

    def stopped_proof():
        info = upgrade.safe_db(source.db)
        return dict(handoff=sha(evidence[receipt]),stopped=stopped_state(fence),
                    catalog=file_sha(source.db),volume=[info.st_dev,info.st_ino])

    def peer_record(peer):
        item = dict(stopped=sha(evidence[closed]),peer=list(peer))
        if control:
            item["control"] = sha(evidence[control_started])
        if witness:
            item["attestation"] = witness
        return signed(host,item)

    def attest_launch():
        return launch_evidence(fence,decode(evidence[closed])["record"],before["services"][units.MANAGER],
                               previous_peer,source.db)

    def confirmed(files,binding,service,peer):
        if control:
            control.check(service)
        active,actual = worker.check_ready(host,service,current=observed(ledger.active(files,binding)))
        expected = dict(before,services=expected_services(peer[2]))
        need(active==expected and active!=before and actual==runtime and service.describe()==active and
             guard.manager_peer(binding)==peer,"unexpected service, topology or runtime after handoff")
        guard.observe(observed(ledger.active(files,binding)),True)
        recheck(files,binding)
        if control:
            control.check(service)
        need(guard.manager_peer(binding)==peer and service.describe()==active,"concurrent Manager activation")
        return active

    if resume:
        evidence[receipt] = signed(host,dict(proof,fence=fence))
        if switched and online:
            stamp = decode(trusted(closed,private=True).read_bytes())["record"]
            need(stamp["handoff"]==sha(evidence[receipt]),"different stopped handoff")
            evidence[closed] = signed(host,stamp)
            if control:
                control.load(folder,evidence,switched)
            if attest:
                checkpoint(folder,evidence)
                witness = attest_launch()
            else:
                recorded = decode(trusted(started,private=True).read_bytes())["record"]
                if "attestation" in recorded:
                    witness = attest_launch()
                evidence[started] = peer_record(previous_peer)
        elif not online and (switched or not absent(closed)):
            evidence[closed] = signed(host,stopped_proof())
            if control:
                control.load(folder,evidence,switched)
        checkpoint(folder,evidence)
        host.check_inputs()
        host.check_recovery(time.time(),False,scope["baseRuntime"])
    if online:
        if switched:
            confirmed(new,successor,target,previous_peer)
        else:
            need(worker.check_ready(host,source,current=current)==(before,runtime) and
                 guard.manager_peer(scope)==previous_peer,"Worker invocation or release changed")
        inspect_catalog(source.db)
        recheck(files,bound)
        if control:
            control.check(service)
        need(service.describe()==dict(before,services=expected_services(previous_peer[2])) and
             guard.manager_peer(bound)==previous_peer,"Manager changed during inspection")
        if resume and switched:
            # Until scope publication an interrupted candidate's timer
            # correctly rejects the predecessor. Require a fresh clean exit
            # under our exclusive lock before approving any continuation.
            wait_for_tick(old,scope,fence["listeners"],locked_at)
        sockets = inactive(old,scope,locked_at)
        need(not resume or sockets==fence["listeners"],"changed Worker listener")
        fence["listeners"] = sockets
        state = None
    else:
        if switched:
            wait_for_tick(old,scope,fence["listeners"],locked_at)
        with upgrade.stopped(source.db):
            offline(service)
            state = stopped_proof()
            cold(service)
            recheck(files,bound)
            offline(service)
            need(state==stopped_proof(),"stopped service changed during inspection")
    review = dict(action="resume-upgrade",proof=proof,stopped=state,switched=switched,
                  verifier=getattr(args,"verifier_manifest",args.manifest),attest=attest,launch=witness,
                  receipts={p.name:sha(data) for p,data in evidence.items()}) if resume else proof
    approval = upgrade.token(review,int(time.time()),args.approve)
    result = dict(worker.result(old,event),action="resume-upgrade" if resume else "upgrade",
                  currentScope=args.current_scope,scope=pin,configurationRevision=runtime["revision"],
                  proof=seal,synchronous=runtime["synchronous"],automatic=runtime["automatic"])
    if control:
        result["projectControl"] = target.control
    if adoption:
        result["witness"] = entry["witness"]["node"]
    if same:
        result.update(topologyOnly=True,manifest=args.current_manifest,verifier=args.topology_verifier)
    if resume:
        result.update(managerRunning=online,unitsSwitched=switched,handoff=sha(evidence[receipt]))
        if attest:
            result.update(invocation=attest,launchEvidence=digest(witness))
    if not args.approve:
        return dict(result,approval=approval,expires=int(approval[:10])+600)

    def check_kits():
        host.check_inputs()
        if same:
            verify_kit(worker.KIT,args.topology_verifier)
        if adoption:
            need(witness_transition(source,scope,activation,adoption,require_pair=True)==entry["witness"],
                 "witness or controller changed after approval")
        if hasattr(args,"verifier_manifest"):
            verify_kit(worker.KIT,args.verifier_manifest)
        for kit,checksum in ((host.kit,host.manifest),(old.kit,args.current_manifest),(new.kit,args.manifest)):
            verify_kit(kit,checksum)
    check_kits()
    for directory in {p.parent for p in paths}|{new.home}:
        upgrade.check_exchange(directory)
    recheck(files,bound)
    need(inactive(old,scope,locked_at)==fence["listeners"],"Worker changed before handoff")
    upgrade.token(review,int(time.time()),args.approve)

    def append(path,data):
        publish(path,data)
        evidence[path] = data
        checkpoint(folder,evidence)

    def activation_record(files,binding,base,path):
        if not control:
            return base
        return controls.activation(host,files,binding,base,control.peer,
                                   dict(target=pin,name=path.name,sha256=sha(evidence[path])))

    def restore_original():
        if control:
            if control.peer is None:
                with upgrade.stopped(source.db):
                    offline(source)
                    control.start(source)
                    offline(source)
            control.probe(source)
        units.system("start",units.MANAGER)
        peer = launched_peer(scope)
        active = confirmed(old,scope,source,peer)
        base = dict(active=active,scope=args.current_scope,identity=host.journal["identity"])
        rollback_path = folder/"rollback.json"
        record = dict(handoff=sha(evidence[receipt]),activation=base)
        if control:
            record.update(control=control.peer,checkpoints={p.name:sha(data) for p,data in evidence.items()})
        append(rollback_path,signed(host,record))
        replacement = activation_record(old,scope,base,rollback_path)
        controls.verify_activation(host,old,scope,replacement,source,online=True)
        private_swap(old.home/"activation.json",encode(activation),encode(replacement))
        need(old.confirmed(args.current_scope)==replacement and old.access(args.current_scope)==event
             and guard.manager_peer(scope)==peer,"rollback activation not confirmed")
        raise Stop("Installer upgrade failed, previous Manager and Worker restored and verified" +
                   (" with project server and node guard" if control else ""))

    def rollback(failed_peer=None):
        # Only a failed start with *no* new invocation, or a readiness timeout
        # of our exact candidate, can enter here. Never catch a failed check.
        check_kits()
        recheck(new,successor)
        need(check_point(host.target,cfg,log.current,fresh=True)==seal and writer_check(successor)==writer,
             "rollback evidence changed")
        if failed_peer:
            need(evidence[started]==peer_record(failed_peer) and guard.manager_peer(successor)==failed_peer and
                 target.describe()==dict(before,services=expected_services(failed_peer[2])) and
                 target.runtime(inspect_catalog(target.db))==runtime and
                 inactive(old,scope,locked_at)==fence["listeners"] and guard.manager_peer(successor)==failed_peer,
                 "unrecognized candidate during recovery")
            running = manager_state()
            need(running["InvocationID"]==failed_peer[2] and not running["Job"],"candidate changed before stop")
            units.system("stop",units.MANAGER)
            stopped_state(dict(started=running["ActiveEnterTimestampMonotonic"]))
        with upgrade.stopped(source.db):
            offline(target)
            if not failed_peer:
                need(signed(host,stopped_proof())==evidence[closed],"Manager started or catalog changed")
            observed = manager_state()
            cold(target)
            recheck(new,successor)
            offline(target)
            need(manager_state()==observed,"Manager changed during rollback")
            if control and control.peer:
                control.stop(target)
                offline(target)
            for path in reversed(paths):
                worker.exchange(path,desired[path],prior[path])
            units.system("daemon-reload")
            offline(source)
            recheck(old,scope)
        restore_original()

    def finish(peer):
        try:
            active = confirmed(new,successor,target,peer)
        except standard.ManagerUnavailable:
            if online and switched:
                raise
            rollback(peer)
        if adoption:
            check_kits()
            need(check_point(host.target,cfg,log.current,fresh=True)==seal and
                 writer_check(successor)==writer,"topology recovery or writer proof changed")
        verify_handoff(host,new,successor)
        need(ledger.Ledger(new,successor).head==pin and old.access(args.current_scope)==event
             and target.describe()==active,"concurrent grant or activation")
        replacement = activation_record(new,successor,dict(active=active,scope=pin,identity=host.journal["identity"]),started)
        controls.verify_activation(host,new,successor,replacement,target,online=True)
        private_swap(new.scope,encode(scope),encode(successor))
        private_swap(new.home/"activation.json",encode(activation),encode(replacement))
        private_swap(new.home/"ready",args.current_scope.encode(),pin.encode())
        need(new.read_scope(pin)==successor and new.access(pin)==event and
             new.confirmed(pin)==replacement and guard.manager_peer(successor)==peer,
             "handoff not confirmed")
        return dict(result,verified=True,newRecoveryRequired=False)

    def restart_original(stamp):
        check_kits()
        need(check_point(host.target,cfg,log.current,fresh=True)==seal and writer_check(scope)==writer,
             "recovery baseline changed before original Manager restart")
        with upgrade.stopped(source.db):
            recheck(old,scope)
            offline(source)
            need(stamp==stopped_proof(),"Manager changed before original restart")
        restore_original()

    def interrupted_child():
        # These values are independently reconstructed in the supervising
        # process. No exception message or child-supplied path is authority.
        need(not resume and boot_id()==boot and not absent(closed),
             "no signed stop for automatic Installer recovery")
        evidence[receipt] = signed(host,dict(proof,fence=fence))
        stamp = decode(trusted(closed,private=True).read_bytes())["record"]
        need(stamp["handoff"]==sha(evidence[receipt]),"unrelated stopped Manager")
        evidence[closed] = signed(host,stamp)
        if control:
            control.load(folder,evidence,all(trusted(p).read_bytes()==desired[p] for p in desired))
        check_kits()
        if not absent(started):
            peer = guard.manager_peer(successor)
            evidence[started] = peer_record(peer)
            checkpoint(folder,evidence)
            recheck(new,successor)
            need(inactive(old,scope,locked_at)==fence["listeners"] and
                 check_point(host.target,cfg,log.current,fresh=True)==seal and writer_check(successor)==writer,
                 "interrupted Manager evidence changed")
            return finish(peer)
        checkpoint(folder,evidence)
        with upgrade.stopped(source.db):
            need(stopped_proof()==stamp,"interrupted Manager stop changed")
            if all(trusted(path).read_bytes()==prior[path] for path in prior):
                offline(source)
                cold(source)
                recheck(old,scope)
                original = True
            else:
                need(all(trusted(path).read_bytes()==desired[path] for path in desired),
                     "partial service exchange requires review")
                original = False
        if original:
            restart_original(stamp)
        rollback()

    def commit(interrupted):
        if online and not switched:
            if control:
                control.check(source)
            need(source.describe()==before and guard.manager_peer(scope)==previous_peer,
                 "Manager changed before handoff")
            if not resume:
                folder.mkdir(mode=0o700)
                sync_dir(new.home)
                append(receipt,signed(host,dict(proof,fence=fence)))
            need(not interrupted,"interrupted before stop, inspect with resume-upgrade")
            units.system("stop",units.MANAGER)
        if not (switched and online):
            with upgrade.stopped(source.db):
                offline(service)
                stamp = stopped_proof()
                need(state is None or state==stamp,"stopped Manager changed after approval")
                if closed not in evidence:
                    append(closed,signed(host,stamp))
                need(evidence[closed]==signed(host,stamp),"different stopped Manager")
                try:
                    cold(service)
                except (InterruptedError,TimeoutError):
                    # An interrupted read never constitutes proof. Repeat all
                    # cold checks before allowing an unchanged source restart.
                    if switched:
                        raise
                    interrupted.append(None)
                    cold(service)
                recheck(files,bound)
                offline(service)
                need(stamp==stopped_proof(),"Manager changed before service exchange")
                cancel = bool(interrupted) and not switched
                if not switched and not cancel:
                    if control and control.peer:
                        pause = control.stop(source)
                        append(control_closed,signed(host,dict(stopped=sha(evidence[closed]),state=pause)))
                        offline(source)
                        recheck(old,scope)
                        need(stamp==stopped_proof(),"Manager changed during control stop")
                    for path in paths:
                        worker.exchange(path,prior[path],desired[path])
                    units.system("daemon-reload")
                    offline(target)
                    recheck(new,successor)
            if cancel:
                restart_original(stamp)
            if control:
                try:
                    with upgrade.stopped(source.db):
                        offline(target)
                        need(stamp==stopped_proof(),"Manager changed before control launch")
                        if not control.peer:
                            launched = control.start(target)
                            append(control_started,signed(host,dict(stopped=sha(evidence[control_closed]),peer=launched)))
                        offline(target)
                        control.probe(target)
                        recheck(new,successor)
                        offline(target)
                        need(stamp==stopped_proof(),"Manager changed during control launch")
                except controls.NotStarted:
                    rollback()
            try:
                units.system("start",units.MANAGER)
            except Stop:
                # A systemctl timeout is ambiguous. Roll back only if the
                # original inactive state and its exact catalog still exist.
                need(stopped_proof()==stamp,"ambiguous candidate startup")
                rollback()
            peer = launched_peer(successor)
            append(started,peer_record(peer))
        else:
            peer = previous_peer
            if attest:
                upgrade.token(review,int(time.time()),args.approve)
                need(witness==attest_launch() and guard.manager_peer(successor)==peer and
                     inactive(old,scope,locked_at)==fence["listeners"],"Manager launch changed after review")
                checkpoint(folder,evidence)
                append(started,peer_record(peer))
        return finish(peer)

    def apply():
        with upgrade.protected_switch() as interrupted:
            return commit(interrupted)
    if supervised and not resume:
        return upgrade.supervised_switch(apply,interrupted_child)
    return apply()


def run(args):
    topology = getattr(args,"topology_only",False) or args.current_kit==worker.KIT
    need(all((args.current_kit,args.current_manifest,args.current_scope,args.installed_kit,
              args.installed_manifest,args.profile,args.recovery_profile,args.recovery_sha256))
         and (not topology or (getattr(args,"witness_uid",None) and
              not getattr(args,"interrupted_kit",None) and not getattr(args,"interrupted_manifest",None))),
         "supply distinct releases or an explicit same-kit witness, scope and recovery evidence")
    release = verify_kit(worker.KIT,args.manifest)
    need(verify_kit(args.current_kit,args.current_manifest).get("realtimeRecovery")==1 and
         release.get("workerRelease")==1 and release.get("projectControl")==1,
         "missing controlled Worker, timer or release verifier")
    host = Host(args.installed_kit,args.installed_manifest,args.profile)
    host.journal = host.read()
    need(host.kind=="standard" and host.target["identity"]["operation"]==args.operation,
         "wrong project for Worker upgrade")
    kit = worker.KIT
    if topology:
        # A separately verified maintenance kit may drive older installations.
        # Never substitute its manifest, binaries or service units for the deployed kit.
        kit = args.current_kit
        current = verify_kit(kit,args.current_manifest)
        need(current.get("projectControl")==1 and current.get("workerRelease")==1 and
             (kit!=worker.KIT or args.manifest==args.current_manifest),
             "different active Worker manifest or missing control support")
        args = copy.copy(args)
        args.topology_verifier,args.manifest = args.manifest,args.current_manifest
    if getattr(args,"interrupted_kit",None) or getattr(args,"interrupted_manifest",None):
        kit = args.interrupted_kit
        need(args.action=="resume-upgrade" and kit and args.interrupted_manifest and
             kit not in (worker.KIT,args.current_kit) and
             verify_kit(kit,args.interrupted_manifest).get("workerRelease")==1,
             "supply the exact interrupted Worker kit and manifest")
        args = copy.copy(args)
        args.verifier_manifest,args.manifest = args.manifest,args.interrupted_manifest
        args.legacy_interruption = "projectControl" not in verify_kit(kit,args.manifest)
    new = guard.Files(args.operation,kit=kit)
    old = guard.Files(args.operation,kit=args.current_kit)
    with worker.release_lease(host):
        fd = old.lock(True)
        try:
            return handoff(host,old,new,args,supervised=True)
        finally:
            os.close(fd)

"""Install and separately authorize project Worker operations on a verified schema-68 host."""
import argparse
from contextlib import contextmanager
import fcntl
import grp
import http.client
import os
from pathlib import Path
import pwd
import re
import stat
import sys
import time

HERE = Path(__file__).resolve().parent
KIT = HERE.parents[1]
sys.path.insert(0,str(HERE))
from installer_host import (Host, Stop, absent, decode, digest, encode, file_sha, need,
                            publish, serialized, sha, sync_dir, trusted, verify_kit)
import installer_standard as standard
import installer_units as units
from installer_units import MANAGER, system
import installer_upgrade as upgrade
from worker_guard import Files, check_gateway, manager_peer, observe, projection
from worker_inventory import grants, FIELDS, SERVICES, EDGE, WRITES
import worker_ledger

SYSTEM = Path("/etc/systemd/system")


def plan(action, op, scope, evidence, approval,allow=None,budget=None,gateway=None):
    now = int(time.time())
    request = dict(operation=op,action=action,scope=scope,evidence=evidence)
    if action=="grant":
        request.update(allow=allow,budget=budget,gateway=gateway)
    token = upgrade.token(request,now,approval)
    return dict(project="ha.k3s-"+op,action=action,permissions=[] if action=="restore" else grants(action,allow,budget),
                scope=scope,approval=token,expires=int(token[:10])+600,
                **(dict(allow=allow,budget=budget,gateway=gateway) if action=="grant" else {}))


def record(files, pin, previous, review):
    revision = 1 if previous is None else previous["revision"]+1
    event = dict(revision=revision,previous=digest(previous),scope=pin,at=int(time.time()),
                 actor=str(os.getuid()),action=review["action"],permissions=review["permissions"],
                 approvalSHA256=sha(review["approval"].encode()))
    if review["action"]=="grant":
        event.update(allow=review["allow"],budget=review["budget"],gateway=review["gateway"])
    # The append-only sequence is the audit trail. An interrupted append makes
    # the previous grant unusable rather than silently retaining it.
    if previous is None:
        need(absent(files.current),"unexpected authorization")
    else:
        need(files.access(pin)==previous,"stale Worker authorization")
    publish(files.home/(str(revision)+".json"),encode(event))
    pointer = encode(dict(revision=revision,event=digest(event)))
    if previous is None:
        publish(files.current,pointer)
    else:
        pending = files.home/"next.json"
        publish(pending,pointer)
        need(decode(trusted(files.current,private=True).read_bytes())==
             dict(revision=revision-1,event=digest(previous)),"Worker authorization changed")
        os.replace(pending,files.current)
        sync_dir(files.home)
    need(files.access(pin)==event,"Worker event was not committed")
    return event


def result(files,event):
    allowed = set(event["permissions"])
    return dict(project="ha.k3s-"+files.op,revision=event["revision"],state=event["action"],
                permissions=event["permissions"],runtimeWrite=bool(allowed.intersection((*FIELDS,*SERVICES))),
                realtimeRecovery="realtimeRecover" in allowed,
                functionWrite=bool(allowed.intersection(("deploy","rollback",*EDGE))-{"logs"}),budget=event.get("budget"))


def authorize(files, manifest, action, approval,allow=None,budget=None,gateway=None):
    lock = files.lock(True)
    try:
        pin = file_sha(trusted(files.scope,private=True))
        scope = files.read_scope(pin)
        need(scope["manifest"]==manifest,"different Worker kit")
        files.confirmed(pin)
        event = files.access(pin)
        # Withdrawal never depends on an available DB, a remote escrow key or
        # a healthy Manager. It can only take rights away from this exact scope.
        evidence = dict(event=digest(event))
        if action!="revoke":
            files.verify_files(scope)
            evidence["manager"] = manager_peer(scope)
            current = worker_ledger.active(files,scope)
            evidence["inventory"] = digest([current.get("head"),observe(current,True)])
            if action=="grant":
                need(files.confirmed(pin)["active"]["services"][MANAGER]==evidence["manager"][2],
                     "unregistered writer activation")
                need(scope.get("protocol")==2 and event["action"] in ("versions","grant"),
                     "approve a version inventory before granting writes")
                need(allow!=event.get("allow") or budget!=event.get("budget") or gateway!=event.get("gateway"),
                     "unchanged grant")
                grants(action,allow,budget)
                need("realtimeRecover" not in allow or scope.get("realtimeRecovery")==1,
                     "this Worker has no registered Realtime recovery timer")
                check_gateway(dict(budget=budget,gateway=gateway))
                from worker_executor import check_grant
                evidence["writer"] = check_grant(scope,current,budget,allow)
            need(evidence["manager"]==manager_peer(scope),"Manager changed during preflight")
        if action=="status":
            check_gateway(event)
            if event["action"]=="grant":
                need(files.confirmed(pin)["active"]["services"][MANAGER]==evidence["manager"][2],
                     "unregistered writer activation")
            return result(files,event)
        if action=="revoke":
            need(event["permissions"],"Worker has no grant to revoke")
        elif action!="grant":
            need(action in ("names","versions") and action!=event["action"],"unchanged or unknown permission")
        review = plan(action,files.op,pin,evidence,approval,allow,budget,gateway)
        if approval is None:
            return review
        need(files.read_scope(pin)==scope,"grant scope changed")
        check_gateway(review)
        return result(files,record(files,pin,event,review))
    finally:
        os.close(lock)


def override(service):
    return service.services[MANAGER].content(service.settings(MANAGER,service.host.journal["pin"]))


def overrides(service):
    result = {service.services[MANAGER].path:override(service)}
    if service.layout.root:
        for name in (service.layout.servers, service.layout.guard):
            unit = service.services[name]
            result[unit.path] = unit.content(service.settings(name,service.host.journal["pin"]))
    return result


def registered_service(host, files, scope):
    service = standard.Standard(host,inventory_kit=files.kit)
    if "projectControl" in scope:
        service.bind_control()
        need(scope.get("handoffs") and encode(scope["projectControl"])==encode(service.control),
             "unrecognized project control registration")
    return service


def check_launch(host, service):
    need(host.journal["phase"]=="ready" and service.view and not service.worker and
         "repository" in host.target and "SBI_PROJECT_INVENTORY" not in service.env,
         "a verified standard project without a legacy Worker is required")
    gate = upgrade.gate(service,host.journal["pin"],"release")
    need(not gate.is_symlink() and gate.is_file() and gate.read_bytes()==host.journal["pin"].encode()
         and gate.stat().st_mode & 0o777 == 0o444,"original launch authorization changed")
    if hasattr(host,"release_check") and callable(host.release_check):
        host.release_check()


@contextmanager
def release_lease(host):
    """Exclude new UI and monitor RPCs before taking any Worker or project lock.

    The startup receipt remains read-only. Never create or replace it. The
    kernel releases this additional lock even on an unexpected process exit.
    """
    pin = host.journal["pin"]
    need(host.journal["phase"]=="ready" and re.fullmatch("[a-f0-9]{64}",pin),
         "no completed Installer admission")
    path = units.DATA.resolve(strict=True)/("upgrade-"+pin+".release")
    fd = os.open(path,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        def check():
            current = path.lstat()
            need(os.path.samestat(info,current) and stat.S_ISREG(current.st_mode) and
                 stat.S_IMODE(current.st_mode)==0o444 and current.st_nlink==1 and
                 os.pread(fd,65,0)==pin.encode(),"release receipt replaced or modified")
        check()
        # Readers have a short drain window. Do not stop services, replay any
        # operation or relax the exact listener counts during the handoff.
        deadline = time.monotonic()+30
        while True:
            try:
                fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB)
                break
            except BlockingIOError:
                need(time.monotonic()<deadline,"Manager project request still in progress")
                time.sleep(0.1)
        check()
        host.release_check = check
        try:
            yield
            check()
        finally:
            del host.release_check
    finally:
        os.close(fd)


def registered_runtime(host,current):
    base = current["baseRuntime"]
    need(base==host.journal["review"]["runtime"],"different original runtime")
    if current.get("witness"):
        proof = current["witness"]
        need(not base["automatic"] and proof["origin"]==base["journal"] and
             current.get("topologyReceipt",{}).get("origin",current["journal"])==proof["journal"],
             "invalid witness predecessor")
        base = dict(base,automatic=True,journal=proof["journal"],records=proof["records"])
    if current.get("topologyReceipt"):
        receipt=current["topologyReceipt"]
        need(base["automatic"] and receipt["origin"]==base["journal"] and
             receipt["journal"]==current["journal"],"invalid topology predecessor")
        base=dict(base,journal=receipt["journal"],writer=receipt["writer"])
    return dict(base,assets=current["assets"],revision=current["revision"],functionsSHA256=current["functions"])


def check_ready(host, service, *, current=None):
    check_launch(host,service)
    service.check(True,held=False)
    before = service.describe()
    if current is None:
        identity, runtime = upgrade.observe(host,service,service.db,68)
        host.check_recovery(time.time(),False,runtime)
    else:
        # Authenticate the original catalog, service, recovery point and all
        # unchanged runtime facts. Only the signed Worker chain advances these
        # three values. Never attest the old point as a backup of newer code.
        base = current["baseRuntime"]
        upgrade.safe_db(service.db)
        report = host.inspect(service.db,service.env,68)
        identity = digest([upgrade.equivalent(report),base])
        runtime = service.runtime(report)
        need(runtime==registered_runtime(host,current),"unrecorded runtime change")
        host.check_recovery(time.time(),False,base)
    need(identity==host.journal["identity"] and service.describe()==before and
         runtime["configuration"]=="read-only" and not runtime["workerLimits"] and
         host.read()==host.journal,"catalog, runtime or active Manager changed")
    return before,runtime


def make_scope(files,host,old,new,runtime,manifest):
    need(old.args.operation==files.op and old.project==old.worker_binding["project"] and
         old.original()==new.original() and old.gid>0,"different project or management services")
    paths = [standard.KUBE, old.layout.join, standard.manager.ROOT/"binding",
             standard.manager.ROOT/"token", standard.manager.ROOT/"manager.env"]
    if old.layout.root:
        paths.append(old.layout.root/"binding.json")
    definitions = {u:list(map(str,units.files(u))) for u in old.names+[old.layout.socket]}
    for definition in definitions.values():
        paths.extend(definition)
    paths.extend((files.kit/"scripts/k3s").glob("*.py"))
    paths.extend((host.kit/"scripts/k3s").glob("*.py"))
    checks = {str(p):file_sha(trusted(p)) for p in paths}
    # Reconstruct both sides even after an interrupted exchange. Never sign
    # whatever happens to be in the loaded drop-ins.
    for path,content in overrides(new).items():
        need(str(path) in checks,"missing registered Installer override")
        checks[str(path)] = sha(content)
    scope = dict(kit=str(files.kit),manifest=manifest,machine=file_sha(Path("/etc/machine-id")),
                protocol=2,realtimeRecovery=1,assets=runtime["assets"],baseRuntime=runtime,
                target=host.target,binding=old.worker_binding,view=old.view,server=old.args.server,
                control=str(old.layout.control),gate=host.journal["pin"],unitFiles=definitions,
                gid=old.gid,starter=str(old.layout.starter),inputs=checks,binary=file_sha(files.kit/"bin/manager"),
                source=host.binding,receipt=file_sha(host.state/"receipt.json"),original=sha(override(old)),
                journal=runtime["journal"],functions=runtime["functionsSHA256"],revision=runtime["revision"])
    if new.control:
        scope["projectControl"] = new.control
    return scope


def check_paths(files):
    trusted(files.home.parent,directory=True)
    trusted(SYSTEM,directory=True)
    need(absent(files.home) and absent(files.socket) and absent(files.socket.with_suffix(".enrolling")) and
         absent(SYSTEM/(MANAGER+".d")/"zz-sbi-installer.inventory-pending") and
         absent(SYSTEM/"sockets.target.wants"/files.listener),"Worker installation already exists")
    need(absent(files.writer_socket) and absent(SYSTEM/"sockets.target.wants"/(files.writer+".socket")),
         "existing Worker executor")
    need(absent(SYSTEM/"timers.target.wants"/(files.recovery+".timer")),"existing recovery timer")
    for unit in (files.listener,files.service,files.writer+".socket",files.writer+"@.service",
                 files.recovery+".timer",files.recovery+".service"):
        need(absent(SYSTEM/unit) and absent(SYSTEM/(unit+".d")) and
             units.prop(unit,"LoadState")=="not-found" and not units.prop(unit,"DropInPaths"),
             "existing or conflicting Worker unit")
    for user in (files.user,files.writer_user):
        for lookup in (pwd.getpwnam,grp.getgrnam):
            try:
                lookup(user)
            except KeyError:
                continue
            raise Stop("Worker identity already assigned")


def exchange(path,expected,new):
    # Keep both definitions until the exact displaced bytes have been verified.
    pending = path.with_suffix(".inventory-pending")
    need(trusted(path).read_bytes()==expected,"Manager override changed")
    publish(pending,new,0o644)
    need(trusted(path).read_bytes()==expected and trusted(pending).read_bytes()==new,
         "Manager switch conflict")
    upgrade.atomic_swap(path,pending)
    sync_dir(path.parent)
    need(trusted(path).read_bytes()==new and trusted(pending).read_bytes()==expected,
         "Manager definition changed during switch")
    units.remove(pending,expected)


def switch(host, before, source, target):
    need(source.describe()==before and host.read()==host.journal,"service changed before Manager switch")
    units.idle_guard(source.layout)
    path = source.services[MANAGER].path
    need(absent(path.with_suffix(".inventory-pending")),"unfinished Manager override")
    system("stop",MANAGER)
    # Neither the server/guard nor the catalog are switched or migrated.
    stopped = dict(before["services"],**{MANAGER:None})
    need(source.snapshot(True,source.names[1:])==stopped and source.local_records()==before["records"],
         "concurrent project operation")
    with upgrade.stopped(source.db):
        with upgrade.cold_copy(source.db) as copy:
            need(upgrade.observe(host,source,copy,68)[0]==host.journal["identity"],
                 "identity changed while stopping Manager")
        need(source.snapshot(True,source.names[1:])==stopped,"service changed while Manager was stopped")
        exchange(path,override(source),override(target))
        system("daemon-reload")
        need(target.snapshot(True,target.names[1:])==stopped,"unexpected Manager override")
    system("start",MANAGER)
    active,runtime = check_ready(host,target)
    need(active==dict(before,services=dict(stopped,**{MANAGER:active["services"][MANAGER]})) and
         re.fullmatch("[0-9a-f]{32}",active["services"][MANAGER]) and
         active["services"][MANAGER]!=before["services"][MANAGER],"unrelated service changed")
    return active,runtime


def install(files,host,manifest,approval):
    check_paths(files)
    old = standard.Standard(host)
    new = standard.Standard(host,inventory_kit=KIT)
    need(not units.proc_env(units.process(MANAGER)).get("SBI_PROJECT_INVENTORY"),"another Worker is active")
    before,runtime = check_ready(host,old)
    need(before==host.journal["active"],"original service invocation changed")
    scope = make_scope(files,host,old,new,runtime,manifest)
    original_inputs = scope["inputs"].copy()
    original_inputs[str(old.services[MANAGER].path)] = scope["original"]
    _,scope["projection"] = projection(dict(scope,inputs=original_inputs),True)
    pin = digest(scope)
    need(absent(files.home.with_name(files.home.name+"-"+pin)),"existing Worker return archive")
    definitions = files.definitions(scope)
    review = plan("install",files.op,pin,dict(active=before,units={k:sha(v) for k,v in definitions.items()}),approval)
    if approval is None:
        return review
    host.check_inputs()
    check_paths(files)
    upgrade.check_exchange(old.services[MANAGER].path.parent)
    verify_kit(KIT,manifest)
    verify_kit(host.kit,host.manifest)
    need(host.journal==host.read() and old.describe()==before,"activation changed after preflight")
    files.home.mkdir(mode=0o700)
    sync_dir(files.home.parent)
    worker_ledger.initialize(files)
    publish(files.scope,encode(scope))
    receipt = trusted(host.state/"receipt.json",private=True).read_bytes()
    need(sha(receipt)==scope["receipt"],"Installer receipt changed")
    publish(files.home/"installer-original.json",receipt)
    event = record(files,pin,None,review)
    for unit,data in definitions.items():
        publish(SYSTEM/unit,data,0o644)
    system("daemon-reload")
    for unit in definitions:
        need(units.files(unit)==[SYSTEM/unit] and trusted(SYSTEM/unit).read_bytes()==definitions[unit],
             "unexpected Worker unit or override")
    system("enable","--now",*files.listeners(scope),*files.timers(scope))
    files.verify_files(scope)
    marker = files.socket.with_suffix(".enrolling")
    publish(marker,pin.encode())
    try:
        active,actual = switch(host,before,old,new)
        probe = http.client.HTTPConnection("127.0.0.1",new.port,timeout=32)
        try:
            probe.request("GET","/health/ready")
            response = probe.getresponse()
            need(response.status==204 and response.getheader("X-SBI-Inventory-Enrolled")=="1",
                 "Manager did not confirm the unprivileged Worker handshake")
        finally:
            probe.close()
    finally:
        units.remove(marker,pin.encode())
    need(actual==runtime and files.read_scope(pin)==scope and files.access(pin)==event,
         "Worker activation conflict")
    files.verify_files(scope)
    need(manager_peer(scope)[2]==active["services"][MANAGER],"Manager restarted after enrollment")
    observe(scope,True)
    need(new.describe()==active,"services changed after enrollment")
    publish(files.home/"activation.json",encode(dict(active=active,scope=pin,identity=host.journal["identity"])))
    publish(files.home/"ready",pin.encode())
    files.confirmed(pin)
    return result(files,event)


def verify(files,host,manifest):
    """Re-attest the original signed release and its separately installed Manager."""
    fd = files.lock(False)
    try:
        pin = file_sha(trusted(files.scope,private=True))
        scope = files.read_scope(pin)
        activation = files.confirmed(pin)
        event = files.access(pin)
        old = standard.Standard(host)
        new = registered_service(host,files,scope)
        files.verify_files(scope)
        check_gateway(event)
        need(scope["manifest"]==manifest and scope["source"]==host.binding and
             file_sha(trusted(files.home/"installer-original.json",private=True))==scope["receipt"] and
             manager_peer(scope)[2]==activation["active"]["services"][MANAGER],"different Worker activation")
        current = worker_ledger.active(files,scope)
        changed = current.get("head",pin)!=pin
        if changed or scope.get("handoffs"):
            active,runtime = check_ready(host,new,current=current)
        else:
            active,runtime = check_ready(host,new)
        expected = make_scope(files,host,old,new,scope.get("baseRuntime",runtime),manifest)
        if scope.get("handoffs"):
            import worker_release
            worker_release.verify_handoff(host,files,scope)
            expected["handoffs"] = scope["handoffs"]
            worker_release.carry_witness(expected,scope["handoffs"])
        observe(current,True)
        import installer_control
        installer_control.verify_activation(host,files,scope,activation,new,online=True)
        need(activation["active"]==active and activation["identity"]==host.journal["identity"] and
             scope==dict(expected,projection=scope["projection"]) and new.describe()==active and
             files.access(pin)==event and files.read_scope(pin)==scope and host.read()==host.journal,
             "Worker activation or project changed")
        return dict(result(files,event),verified=True,schema=68,automatic=runtime["automatic"],
                    newRecoveryRequired=changed,configurationRevision=runtime.get("revision"),
                    synchronous=runtime["synchronous"],configuration=runtime["configuration"],
                    **({"projectControl":scope["projectControl"]} if "projectControl" in scope else {}))
    finally:
        os.close(fd)


def restore(files,host,manifest,approval):
    """Explicitly withdraw the add-on and return to the same schema-68 Manager.

    A stopped Manager is recoverable only at a known override boundary. There
    is no adoption of a different catalog, PID, service, or runtime.
    """
    fd = files.lock(True)
    try:
        pin = file_sha(trusted(files.scope,private=True))
        scope = files.read_scope(pin)
        event = files.access(pin)
        need(not event["permissions"],"revoke the inventory grant before restoring Manager")
        need(not scope.get("handoffs") and worker_ledger.active(files,scope).get("head",pin)==pin,
             "runtime changed since enrollment, retain the Worker and establish a new recovery baseline")
        history = files.home.with_name(files.home.name+"-"+pin)
        need(absent(history) and absent(files.home/"returned.json") and absent(files.socket.with_suffix(".enrolling")),
             "conflicting Worker return state")
        if not absent(files.home/"ready"):
            files.confirmed(pin)
        old = standard.Standard(host)
        new = standard.Standard(host,inventory_kit=KIT)
        path = old.services[MANAGER].path
        original = trusted(files.home/"installer-original.json",private=True).read_bytes()
        need(host.journal["phase"]=="ready" and host.binding==scope["source"] and
             scope["manifest"]==manifest and scope["receipt"]==sha(original)==file_sha(host.state/"receipt.json")
             and scope["original"]==sha(override(old)) and scope["target"]==host.target and
             scope["inputs"][str(path)]==sha(override(new)) and absent(path.with_suffix(".inventory-pending")),
             "Worker return boundary changed")
        files.verify_files(scope)
        live = trusted(path).read_bytes()
        need(live in (override(old),override(new)),"foreign Manager definition")
        current = old if live==override(old) else new
        state = units.prop(MANAGER,"ActiveState")
        prior = host.journal["active"]
        if state=="active":
            before,_ = check_ready(host,current)
            if not absent(files.home/"activation.json"):
                activation = decode(trusted(files.home/"activation.json",private=True).read_bytes())
                need(current is new and activation==dict(active=before,scope=pin,identity=host.journal["identity"]),
                     "active Worker Manager changed")
            elif current is old:
                need(before==prior,"original Manager process changed")
        else:
            need(state in ("inactive","failed") and units.prop(MANAGER,"MainPID")=="0" and
                 absent(files.home/"ready"),"unexpected Manager state")
            current.services[MANAGER].check(True,current.settings(MANAGER,host.journal["pin"]),False,failed_ok=True)
            before = dict(prior,services=dict(prior["services"],**{MANAGER:None}))
            with upgrade.stopped(old.db),upgrade.cold_copy(old.db) as copy:
                need(upgrade.observe(host,old,copy,68)[0]==host.journal["identity"],"closed catalog changed")
        need(before==dict(prior,services=dict(prior["services"],**{MANAGER:before["services"][MANAGER]}))
             and old.local_records()==prior["records"],"server or guard changed")
        host.check_inputs()
        review = plan("restore",files.op,pin,dict(event=digest(event),active=before,
                      definition=sha(live),state=state),approval)
        if approval is None:
            return review
        need(files.access(pin)==event and host.read()==host.journal,"authorization changed during return")
        if state=="active":
            active = before if current is old else switch(host,before,new,old)[0]
        else:
            if state=="failed":
                system("reset-failed",MANAGER)
            need(current.snapshot(True,current.names[1:])==before["services"],"service resumed during return")
            with upgrade.stopped(old.db),upgrade.cold_copy(old.db) as copy:
                need(upgrade.observe(host,old,copy,68)[0]==host.journal["identity"],"closed catalog changed")
                if current is new:
                    exchange(path,override(new),override(old))
                    system("daemon-reload")
                need(old.snapshot(True,old.names[1:])==before["services"],"original Manager not restored")
            system("start",MANAGER)
            active,_ = check_ready(host,old)
        need(active==dict(prior,services=dict(prior["services"],**{MANAGER:active["services"][MANAGER]}))
             and files.read_scope(pin)==scope,"return service mismatch")
        files.verify_files(scope)
        triggers = files.listeners(scope)+files.timers(scope)
        system("disable","--now",*triggers)
        need(absent(files.socket) and absent(files.writer_socket) and
             all(units.prop(unit,"ActiveState")=="inactive" for unit in triggers) and
             (not files.timers(scope) or units.prop(files.recovery+".service","ActiveState") in ("inactive","failed")),
             "Worker socket or recovery task still active")
        for unit,data in files.definitions(scope).items():
            units.remove(SYSTEM/unit,data)
        system("daemon-reload")
        need(old.describe()==active and host.read()==host.journal,"unconfirmed Manager return")
        # Archive the exact original signed receipt. Re-attest only the new
        # Manager invocation, so the original verification and rollback still work.
        need(absent(history),"duplicate Worker history")
        publish(files.home/"returned.json",encode(dict(active=active,approvalSHA256=sha(approval.encode()))))
        files.home.rename(history)
        sync_dir(history.parent)
        host.save("ready",active=active,workerReturn=dict(scope=pin,previous=scope["receipt"]))
        return dict(project=old.project,state="restored",schema=68,permissions=[])
    finally:
        os.close(fd)


def reconcile(files,manifest,approval):
    """Confirm a completed rollout after a lost response. Never submit a Kubernetes write."""
    import worker_executor
    from worker_guard import project
    fd = files.lock(True)
    try:
        pin = file_sha(trusted(files.scope,private=True))
        scope = files.read_scope(pin)
        activation = files.confirmed(pin)
        event = files.access(pin)
        caller = manager_peer(scope)
        need(scope["manifest"]==manifest and scope["protocol"]==2 and
             activation["active"]["services"][MANAGER]==caller[2],"unregistered recovery context")
        log = worker_ledger.Ledger(files,scope,inspect_pending=True)
        need(log.pending and log.saved,"no recoverable prepared release")
        review = log.pending["review"]
        def check():
            files.verify_files(scope)
            check_gateway(event)
            need(files.read_scope(pin)==scope and files.confirmed(pin)==activation and
                 files.access(pin)==event and manager_peer(scope)==caller,"changed recovery context")
        check()
        # A topology intent has its own signed plan. Comparing it with the
        # pre-change deployment journal first obscures the actual blocker.
        if review["kind"]=="topology":
            need(review["name"] in worker_ledger.TOPOLOGY_ACTIONS,
                 "historical topology intent is read-only; preserve the original receipts")
            raise Stop("verify topology receipt independently with the original confirm-topology plan")
        with project(log.effective(scope),exclusive=True) as (args,_,root,_):
            if review["kind"]=="placement":
                import worker_placement
                state,evidence=worker_placement.verify(log.effective(scope),args,root,event,log,review,check)
            else:
                state,evidence = worker_executor.verify_result(log.effective(scope),args,review,log.saved,check)
            token = upgrade.token(["reconcile",pin,log.pending,log.saved,state,evidence,event,activation,caller],
                                  int(time.time()),approval)
            result = dict(project=scope["binding"]["project"],action="reconcile",kind=review["kind"],
                          name=review["name"],before=review["before"],after=review["after"],revision=state["revision"])
            if approval is None:
                return dict(result,approval=token,expires=int(token[:10])+600)
            check()
            log.finish(state,dict(evidence,reconciled=digest(token)))
            need(worker_ledger.Ledger(files,scope).current==state,"receipt not confirmed")
            return dict(result,verified=True)
    finally:
        os.close(fd)


def execute(args):
    need(os.geteuid()==0,"run on the enrolled host as root")
    need(verify_kit(KIT,args.manifest).get("inventoryProtocol")==2,"missing Worker protocol")
    values = (args.parallelism,args.total_ms,args.idle_ms)
    options = (*values,args.gateway_file,args.gateway_sha256)
    need(args.action=="grant" or not args.allow and all(n is None for n in options),"unexpected grant options")
    budget = None
    gateway = None
    if any(n is not None for n in options):
        need(all(n is not None for n in options) and re.fullmatch("[a-f0-9]{64}",args.gateway_sha256),
             "supply the approved concurrency, both timeouts and the gateway file and SHA256")
        budget = dict(zip(("parallelism","totalMs","idleMs"),values))
        gateway = dict(file=args.gateway_file,sha256=args.gateway_sha256)
    files = Files(args.operation)
    need((args.action in ("place-dual","prepare-topology","confirm-topology"))==bool(getattr(args,"role",None)),
         "supply the placement role or topology action")
    need(args.action=="resume-upgrade" or not any(getattr(args,k,None) for k in
         ("attest_invocation","interrupted_kit","interrupted_manifest")),"unexpected continuation arguments")
    need(not getattr(args,"topology_only",False) or
         (args.action in ("upgrade","resume-upgrade") and getattr(args,"witness_uid",None)
          and not getattr(args,"interrupted_kit",None) and not getattr(args,"interrupted_manifest",None)),
         "topology-only requires a witnessed handoff without a release switch")
    need(not getattr(args,"witness_uid",None) or args.action in ("upgrade","resume-upgrade"),
         "witness migration requires an approved Worker upgrade")
    need(args.action=="register-pair" or not (getattr(args,"pair_profile",None) or getattr(args,"pair_sha256",None)),
         "unexpected pair registration options")
    if args.action in ("upgrade","resume-upgrade"):
        import worker_release
        return worker_release.run(args)
    need(not any(getattr(args,k,None) for k in ("current_kit","current_manifest","recovery_profile","current_scope","recovery_sha256")),
         "unexpected Worker upgrade arguments")
    if args.action in ("install","restore","verify","register-pair"):
        need(args.installed_kit and args.installed_manifest and args.profile,
             "supply the verified active kit, manifest and original profile")
        host = Host(args.installed_kit,args.installed_manifest,args.profile)
        host.journal = host.read()
        need(host.kind=="standard" and host.target["identity"]["operation"]==files.op,
             "different deployment or project")
        if args.action=="register-pair":
            import installer_trust
            need(args.pair_profile and args.pair_sha256 and not sys.stdin.isatty(),
                 "supply a pinned profile and the mixed peer SSH key on stdin")
            key = sys.stdin.buffer.read(32768).decode()
            return installer_trust.register(host,files,args,key)
        if args.action=="verify":
            need(args.approve is None,"verify is read-only")
            with release_lease(host):
                return verify(files,host,args.manifest)
        if args.action=="restore":
            return restore(files,host,args.manifest,args.approve)
        return install(files,host,args.manifest,args.approve)
    need(not (args.installed_kit or args.installed_manifest or args.profile) and
         (not args.approve or args.action!="status"),"unexpected Worker arguments")
    if args.action in ("place-dual","prepare-topology","confirm-topology"):
        import worker_placement
        return worker_placement.run(files,args.manifest,args.role,args.approve,action=args.action)
    if args.action=="recover-realtime":
        import worker_realtime
        return worker_realtime.run(files,file_sha(trusted(files.scope,private=True)),
                                   manifest=args.manifest,approval=args.approve)
    if args.action=="reconcile":
        return reconcile(files,args.manifest,args.approve)
    return authorize(files,args.manifest,args.action,args.approve,sorted(args.allow) if args.allow else None,budget,gateway)


def main():
    parser = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("action",choices=("register-pair","upgrade","resume-upgrade","install","names","versions","grant","revoke","status","verify","restore","reconcile","recover-realtime","place-dual","prepare-topology","confirm-topology"))
    parser.add_argument("--role",choices=("rest","functions","auth","storage","pair","single","election"))
    parser.add_argument("--allow",action="append",choices=WRITES)
    parser.add_argument("--parallelism",type=int)
    parser.add_argument("--total-ms",type=int)
    parser.add_argument("--idle-ms",type=int)
    parser.add_argument("--gateway-file")
    parser.add_argument("--gateway-sha256")
    parser.add_argument("--operation",required=True)
    parser.add_argument("--manifest",required=True,help="Trusted SHA256 of this kit's SHA256SUMS")
    parser.add_argument("--attest-invocation",help="Re-attest this exact first Manager invocation using PID 1 evidence")
    parser.add_argument("--interrupted-kit",type=Path)
    parser.add_argument("--interrupted-manifest")
    parser.add_argument("--current-kit",type=Path)
    parser.add_argument("--current-manifest")
    parser.add_argument("--current-scope")
    parser.add_argument("--pair-profile",type=Path)
    parser.add_argument("--pair-sha256")
    parser.add_argument("--topology-only",action="store_true",
                        help="Keep the verified deployed kit and adopt its first registered witness")
    parser.add_argument("--witness-uid",help="Explicitly approve a registered witness by Kubernetes node UID")
    parser.add_argument("--recovery-profile",type=Path)
    parser.add_argument("--recovery-sha256")
    parser.add_argument("--installed-kit",type=Path)
    parser.add_argument("--installed-manifest")
    parser.add_argument("--profile",type=Path)
    parser.add_argument("--approve",help="Without this token, changes are only planned")
    args = parser.parse_args()
    need(sys.flags.isolated and sys.dont_write_bytecode and os.geteuid()==0 and sys.platform=="linux",
         "run locally as root with python3 -IB")
    os.umask(0o077)
    os.environ.clear()
    os.environ.update(PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",HOME="/root",LC_ALL="C")
    with serialized():
        print(encode(execute(args)).decode())


if __name__=="__main__":
    try:
        main()
    except Stop as error:
        sys.exit(str(error))
    except Exception:
        sys.exit("Project Worker inspection failed. Check the binding, readiness and local service state.")

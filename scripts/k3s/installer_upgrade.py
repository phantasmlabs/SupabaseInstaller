"""Offline Installer management-plane switch. Run from the verified kit with python3 -IB."""
import argparse
import contextlib
import ctypes
import fcntl
import hmac
import os
import platform
from pathlib import Path
import re
import signal
import shutil
import stat
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
sys.path.insert(0,str(HERE))
from installer_host import (Host, Stop, absent, command, decode, digest, encode, file_sha, need, publish,
                            manager_environment, serialized, sync_dir, trusted, verify_kit, wait_for)


def safe_db(path):
    info = path.lstat()
    need(path.is_absolute() and path.resolve(strict=True)==path and stat.S_ISREG(info.st_mode)
         and info.st_nlink==1 and info.st_size>0 and not info.st_mode & 0o022, "unsafe Manager database")
    return info


@contextlib.contextmanager
def stopped(path):
    safe_db(path)
    lock = Path(str(path)+".worker.lock")
    fd = os.open(lock, os.O_RDWR | os.O_NOFOLLOW)
    try:
        info = os.fstat(fd)
        need(stat.S_ISREG(info.st_mode) and info.st_nlink==1, "invalid Manager lock")
        fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB)
        yield
        need(os.path.samestat(info,lock.lstat()),"Manager lock replaced")
    finally:
        os.close(fd)


def closed(path):
    # Only swap self-contained files. Never discard or checkpoint a live WAL.
    need(absent(Path(str(path)+"-journal")), "rollback journal remains on closed catalog")
    for suffix in ("-wal","-shm"):
        side = Path(str(path)+suffix)
        if absent(side):
            continue
        st=side.lstat()
        need(stat.S_ISREG(st.st_mode) and st.st_nlink==1 and (suffix=="-shm" or not st.st_size),
             "catalog has a pending WAL or unexpected sidecar")


def atomic_swap(left, right):
    # Some Linux libcs don't export renameat2. Use the same kernel syscall
    # for the two architectures shipped in the kit. Never fall back to a
    # multi-rename sequence that could leave manager.db absent.
    libc=ctypes.CDLL(None,use_errno=True)
    number={"x86_64":316,"aarch64":276}.get(platform.machine())
    need(sys.platform=="linux" and number is not None,"Linux atomic exchange unavailable")
    args=(-100,os.fsencode(left),-100,os.fsencode(right),2)
    if hasattr(libc,"renameat2"):
        result=libc.renameat2(*args)
    else:
        result=libc.syscall(number,*args)
    need(result==0,"filesystem refused atomic database exchange")


def check_exchange(directory):
    with tempfile.TemporaryDirectory(prefix=".sbi-check-",dir=directory) as tmp:
        a,b=Path(tmp)/"a",Path(tmp)/"b"
        a.write_bytes(b"1")
        b.write_bytes(b"2")
        atomic_swap(a,b)
        need(a.read_bytes()==b"2" and b.read_bytes()==b"1","atomic exchange not supported")
        sync_dir(directory)


def exchange(active, staged, before, after):
    """Both paths are on the same volume. Keep the original at staged, even across power loss."""
    with stopped(active):
        old,new = safe_db(active),safe_db(staged)
        need((old.st_dev,old.st_uid)==(new.st_dev,new.st_uid) and
             file_sha(active)==before and file_sha(staged)==after,
             "catalog bytes or ownership changed before switch")
        for path in (active,staged):
            closed(path)
            with path.open("rb") as f:
                os.fsync(f.fileno())
            # Read-only SQLite may create an empty WAL/index. Retain them
            # outside both DB names. A nonempty WAL always blocks the switch.
            for suffix in ("-shm","-wal"):
                side=Path(str(path)+suffix)
                if not absent(side):
                    dst=staged.parent/("old" if path==active else "new")
                    dst=Path(str(dst)+suffix)
                    need(absent(dst),"sidecar already reserved")
                    os.link(side,dst)
                    os.unlink(side)
            sync_dir(path.parent)
        need(os.path.samestat(old,active.lstat()) and os.path.samestat(new,staged.lstat()),
             "catalog path changed")
        atomic_swap(active,staged)
        sync_dir(active.parent)
        sync_dir(staged.parent)
        need(file_sha(active)==after and file_sha(staged)==before, "catalog exchange not confirmed")


def token(scope, now, approval=None):
    issued=now
    if approval is not None:
        need(re.fullmatch(r"[0-9]{10}\.[a-f0-9]{64}",approval), "missing or invalid approval")
        issued=int(approval[:10])
    result=str(issued)+"."+digest([issued,scope])
    need(0<=now-issued<=600 and (approval is None or hmac.compare_digest(result,approval)),
         "expired plan or deployment, binding, credentials or revision changed")
    return result


def stage_path(service, pin, reverse):
    return service.db.parent/("sbi-"+pin+("-rollback" if reverse else "-candidate"))/"manager.db"


def gate(service, pin, suffix):
    return service.db.parent/("upgrade-"+pin+"."+suffix)


def equivalent(report):
    # Schema number is intentionally different, all the original protected
    # fields and all runtime bindings must be identical in either direction.
    return {key:value for key,value in report.items() if key!="schema"}


@contextlib.contextmanager
def cold_copy(path):
    # Host root must never create SQLite sidecars in a service-owned volume.
    safe_db(path)
    closed(path)
    before=file_sha(path)
    with tempfile.TemporaryDirectory() as tmp:
        copy=Path(tmp)/"manager.db"
        shutil.copyfile(path,copy)
        need(file_sha(copy)==before,"offline copy changed")
        yield copy
        closed(path)
        need(file_sha(path)==before,"closed database changed")


def observe(host,service,db,schema):
    safe_db(db)
    report=host.inspect(db,service.env,schema)
    runtime=service.runtime(report)
    return digest([equivalent(report),runtime]),runtime


def check_previous(host,service,desc,identity,runtime,recovery):
    """Replan a dedicated installation only if the original stop never happened."""
    import installer_units as units
    prior=host.cfg["previousAttempt"]
    need(host.kind=="standard" and service.layout.root and not host.journal and not desc["candidate"]
         and absent(units.STAGE),"unconfirmed pre-stop boundary")
    old=Host(Path(prior["kit"]),prior["manifest"],Path(prior["profile"]))
    expected=dict(host.cfg,state=str(old.state))
    del expected["previousAttempt"]
    need(old.state!=host.state and old.state not in host.state.parents and encode(old.cfg)==encode(expected) and
         hmac.compare_digest(old.master,host.master) and hmac.compare_digest(old.recovery,host.recovery),
         "previous deployment, recovery inputs or state directory changed")
    record=old.read()  # Authenticate the original machine, kit, profile and master key.
    receipt=old.state/"receipt.json"
    need(list(old.state.iterdir())==[receipt] and file_sha(trusted(receipt,private=True))==prior["receiptSHA256"]
         and set(record)=={"binding","phase","pin","identity","at","original","review","recoveryDigest"}
         and record["phase"]=="stopping","previous attempt progressed or receipt changed")
    pin=record["pin"]
    review=record["review"]
    need(record["original"]==desc["source"]==service.original() and
         all(re.fullmatch("[0-9a-f]{32}",desc["services"][name] or "") and
             int(desc["services"][name],16) for name in (units.MANAGER,service.layout.servers))
         and review["servicesSHA256"]==digest(desc) and review["services"]==service.names,
         "original service, process or operation changed")
    need(review["action"]=="apply" and review["deployment"]=="standard" and
         review["release"]==old.release["commit"] and (review["fromSchema"],review["toSchema"])==(64,68)
         and record["identity"]==review["identity"]==identity and review["runtime"]==runtime
         and record["recoveryDigest"]==review["recoveryDigest"]==recovery,
         "previous identity, configuration or recovery evidence differs")
    scope=dict(binding=old.binding,action="apply",services=desc,operation=None,identity=identity,
               recovery=recovery,version=old.release["commit"])
    # Reconstruct the old approval only as historical evidence. A new
    # approval, bound to the new profile and receipt hash, is always required.
    need(record["at"]<=time.time() and pin==digest([old.binding,token(scope,record["at"],review["approval"])])
         and all(absent(stage_path(service,pin,d).parent) for d in (False,True))
         and all(absent(gate(service,pin,f)) for f in ("waiting","release")),
         "previous approval or launch boundary changed")
    return prior["receiptSHA256"]


def plan(host,service,reverse,approval=None):
    record=host.journal
    candidate=reverse
    if reverse:
        need(record.get("phase") in ("ready","released","held"), "not at a confirmed service boundary")
        pin=record["pin"]
        release=gate(service,pin,"release")
        if record["phase"]=="held":
            need(absent(release),"launch boundary changed, inspect service and journal")
        else:
            need(not release.is_symlink() and release.is_file() and release.read_bytes()==pin.encode()
                 and stat.S_IMODE(release.lstat().st_mode)==0o444, "approval record changed")
        prior=stage_path(service,pin,False)
        safe_db(prior)
        need(file_sha(prior)==record["old"] and
             file_sha(trusted(host.state/"manager-64.enc", private=True))==record["backup64"],
             "original catalog or recovery archive changed")
    else:
        need(absent(host.state),"operation already exists, inspect status")
    # An unavailable Manager HTTP endpoint can itself be the reason to
    # roll back. Still check process/lease, services and the entire data plane.
    service.check(candidate,held=reverse)
    initial=service.describe()
    schema=68 if candidate else 64
    host.capacity(service.db)
    evidence,display=observe(host,service,service.db,schema)
    if reverse:
        need(evidence==record["identity"],"rollback target or original project state changed")
        with cold_copy(prior) as old:
            command([host.kit/"bin/manager","inspect-rollback",old],"rollback compatibility",
                    env=manager_environment(service.env,service.db),data=host.master,timeout=180)
    recovery=host.check_recovery(time.time(),not reverse,None if reverse else display)
    desc=service.describe()
    need(desc==initial,"service replaced during preflight")
    previous={}
    if not reverse and host.kind=="standard" and "previousAttempt" in host.cfg:
        previous["previousReceiptSHA256"]=check_previous(host,service,desc,evidence,display,recovery)
    now=int(time.time())
    if reverse:
        need(desc==record.get("active",record["candidate"]), "service replaced after upgrade")
    scope=dict(binding=host.binding,action="rollback" if reverse else "apply",services=desc,
               operation=record.get("pin"),identity=evidence,recovery=recovery,version=host.release["commit"])
    approved=token(scope,now,approval)
    return dict(action=scope["action"],approval=approved,expires=int(approved[:10])+600,
                identity=evidence,release=scope["version"],fromSchema=schema,toSchema=64 if reverse else 68,
                services=service.names,servicesSHA256=digest(desc),deployment=host.kind,runtime=display,
                recoveryDigest=recovery,**previous)


@contextlib.contextmanager
def protected_switch():
    # Do not inherit a blocked signal mask in systemctl or a Manager tool.
    handlers, interrupted = {}, []
    try:
        for signum in (signal.SIGHUP,signal.SIGINT,signal.SIGTERM):
            handlers[signum] = signal.signal(signum,lambda sig,frame: interrupted.append(sig))
        yield interrupted
    finally:
        for signum,handler in handlers.items():
            signal.signal(signum,handler)


def supervised_switch(apply, interrupted):
    """Keep the original leases in a single-threaded local supervisor.

    Only a known interruption of our own child invokes the compensation
    check. Never interpret a rejected operation, unknown exception or lost
    successful reply as permission to write again.
    """
    with protected_switch():
        read_fd,write_fd = os.pipe()
        try:
            child = os.fork()
        except BaseException:
            os.close(read_fd)
            os.close(write_fd)
            raise
        if child==0:
            os.close(read_fd)
            try:
                try:
                    message = dict(result=apply())
                except (KeyboardInterrupt,InterruptedError,TimeoutError):
                    os._exit(75)
                except Stop as error:
                    message = dict(stop=str(error))
                with os.fdopen(write_fd,"wb") as stream:
                    stream.write(encode(message))
                os._exit(0)
            except BaseException:
                os._exit(1)
        os.close(write_fd)
        with os.fdopen(read_fd,"rb") as stream:
            raw = stream.read(65537)
        _,status = os.waitpid(child,0)
        exit_code = os.waitstatus_to_exitcode(status)
        if not raw and exit_code in (75,-signal.SIGKILL):
            return interrupted()
        need(exit_code==0 and 0<len(raw)<=65536,"unconfirmed Installer result, inspect the signed receipt")
        message = decode(raw)
        if "stop" in message:
            raise Stop(message["stop"])
        return message["result"]


def run_switch(host,service,reverse,approval):
    review=plan(host,service,reverse,approval)
    pin=host.journal["pin"] if reverse else digest([host.binding,approval])
    target=stage_path(service,pin,reverse)
    original=stage_path(service,pin,False) if reverse else None
    need(absent(target.parent),"migration target already exists")
    if not reverse:
        need(all(absent(gate(service,pin,f)) for f in ("waiting","release")),"stale launch files")
    source,dest=review["fromSchema"],review["toSchema"]
    prefix="rollback-" if reverse else ""
    identity=review["identity"]
    db=service.db
    check_exchange(db.parent)
    host.check_inputs()
    desc=service.describe()
    need(digest(desc)==review["servicesSHA256"], "service changed before stop")
    if "previousReceiptSHA256" in review:
        need(check_previous(host,service,desc,identity,review["runtime"],review["recoveryDigest"])==
             review["previousReceiptSHA256"],"previous receipt changed before stop")
    host.save(prefix+"stopping",pin=pin,identity=identity,review=review,recoveryDigest=review["recoveryDigest"],
              **({} if reverse else {"original":service.original()}))
    service.stop(reverse)
    with stopped(db):
        closed(db)
        before=file_sha(db)
        host.save(prefix+"stopped",sourceHash=before)
        with cold_copy(db) as copy:
            need(observe(host,service,copy,source)[0]==identity,"project changed during stop")
            backup=host.backup(copy,source)
        need(file_sha(db)==before,"source catalog changed during archive")
    host.save(prefix+"backed-up",**{"backup"+str(source):backup})
    service.stage(target.parent,original)
    safe_db(target)
    with cold_copy(target) as copy:
        need(observe(host,service,copy,dest)[0]==identity, "migrated configuration or runtime changed")
    after=file_sha(target)
    host.save(prefix+"prepared",**{"live68" if reverse else "old":before,
                                   "prepared64" if reverse else "prepared68":after})
    verify_kit(host.kit,host.manifest)
    host.check_inputs()
    service.frozen(reverse)
    exchange(db,target,before,after)
    host.save(prefix+"switched")
    service.activate(not reverse,pin)
    if not reverse:
        waiting=gate(service,pin,"waiting")
        wait_for(lambda: not absent(waiting) and waiting.lstat().st_size==64,
                 "new Manager did not enter maintenance")
        need(waiting.is_file() and not waiting.is_symlink() and waiting.read_bytes()==pin.encode()
             and absent(gate(service,pin,"release")), "wrong maintenance receipt")
        host.save("held",candidate=service.describe())
        return finish_candidate(host,service,approval)
    service.check(False,held=False)
    need(observe(host,service,db,dest)[0]==identity, "post-switch database or workload mismatch")
    host.save("rolled-back",active=service.describe())
    return dict(phase=host.journal["phase"],schema=dest,identity=identity,services=service.names)


def launch_marker(path,pin,mode):
    info=path.lstat()
    need(stat.S_ISREG(info.st_mode) and info.st_nlink==1 and stat.S_IMODE(info.st_mode)==mode
         and info.st_size==len(pin) and path.read_bytes()==pin.encode()
         and os.path.samestat(info,path.lstat()),"Manager launch marker changed")


def finish_candidate(host,service,approval):
    """Complete the same signed launch only. No service start, exchange or replay of release."""
    record=host.journal
    pin=record["pin"]
    need(record["phase"] in ("held","released","ready") and record["review"]["approval"]==approval
         and pin==digest([host.binding,approval]) and record["review"]["identity"]==record["identity"]
         and record["review"]["toSchema"]==68 and record["review"]["release"]==host.release["commit"]
         and record["recoveryDigest"]==record["review"]["recoveryDigest"]
         and record.get("active",record["candidate"])==record["candidate"],"wrong candidate handoff")
    waiting,release=(gate(service,pin,f) for f in ("waiting","release"))
    def check():
        need(host.read()==host.journal and absent(host.state/"receipt.next")
             and service.describe()==record["candidate"],"service or release receipt changed")
        launch_marker(waiting,pin,0o600)
        if host.journal["phase"]=="held":
            need(absent(release),"unacknowledged release, inspect launch receipt")
        else:
            launch_marker(release,pin,0o444)
    check()
    prior=stage_path(service,pin,False)
    safe_db(prior)
    need(file_sha(prior)==record["old"]==record["sourceHash"] and
         file_sha(trusted(host.state/"manager-64.enc",private=True))==record["backup64"],
         "changed rollback evidence during handoff")
    if record["phase"]=="held":
        service.check(True,held=True)
        need(observe(host,service,service.db,68)[0]==record["identity"],
             "identity conflict, Manager remains closed")
    verify_kit(host.kit,host.manifest)
    host.check_inputs()
    if record["phase"]=="held":
        check()
        publish(release,pin.encode(),0o444)
        host.save("released")
    service.check(True,held=False)
    need(observe(host,service,service.db,68)[0]==record["identity"],"post-switch database or workload mismatch")
    check()
    if host.journal["phase"]!="ready":
        host.save("ready",active=record["candidate"])
    return dict(phase="ready",schema=68,identity=record["identity"],services=service.names)


def recover(host,service,approval=None,*,interrupted_approval=None):
    """Abort only a provably unopened launch. Never discard a possible 068 write."""
    record=host.journal
    need(record.get("phase") in ("stopped","backed-up","prepared","switched"),
         "unsafe recovery boundary, use normal rollback after a launch")
    pin=record["pin"]
    db=service.db
    staging=stage_path(service,pin,False)
    need(all(absent(gate(service,pin,f)) for f in ("waiting","release")),
         "Manager entered maintenance or was released, use rollback-plan")
    services=service.interrupted()
    with stopped(db):
        closed(db)
        active=file_sha(db)
        switched=active!=record["sourceHash"]
        if switched:
            need(record["phase"] in ("prepared","switched") and active==record["prepared68"]
                 and file_sha(trusted(host.state/"manager-64.enc",private=True))==record["backup64"],
                 "candidate was opened or recovery evidence changed")
            safe_db(staging)
            closed(staging)
            need(file_sha(staging)==record["old"]==record["sourceHash"],"rollback bytes changed")
        else:
            need(record["phase"]!="switched","unexplained catalog exchange")
        old=staging if switched else db
        with cold_copy(old) as copy:
            need(observe(host,service,copy,64)[0]==record["identity"],"original project or runtime changed")
    now=int(time.time())
    host.check_recovery(time.time(),False)
    scope=dict(action="recover",receipt=digest(record),services=services,catalog=active)
    approved=token(scope,now,approval)
    if interrupted_approval is not None:
        # Same invocation only. Other stages may still own a running stage
        # helper or a pending systemd/Docker job and require manual review.
        need(approval is None and record["phase"] in ("stopped","prepared") and
             record["review"]["approval"]==interrupted_approval and
             pin==digest([host.binding,interrupted_approval]) and
             absent(host.state/"receipt.next") and service.original()==record["original"],
             "interrupted release is outside an authenticated recovery boundary")
    elif approval is None:
        return dict(action="recover",approval=approved,expires=now+600,identity=record["identity"],
                    services=service.names,exchange=switched)
    verify_kit(host.kit,host.manifest)
    host.check_inputs()
    need(service.interrupted()==services and host.read()==record,"service changed before recovery")
    service.suspend(services)
    host.save("recovering")
    if switched:
        exchange(db,staging,active,record["old"])
    with stopped(db):
        need(file_sha(db)==record["sourceHash"],"original changed before restart")
        closed(db)
    service.restore(pin)
    service.check(False,held=False)
    need(observe(host,service,db,64)[0]==record["identity"],"recovered identity changed")
    host.save("rolled-back",active=service.describe())
    return dict(phase="rolled-back",schema=64,services=service.names)


def execute(host,action,approval):
    if not absent(host.state):
        host.journal=host.read()
    if action=="scope":
        return dict(targetSHA256=digest(host.target),deployment=host.kind)
    inventory = False
    if host.kind=="standard":
        operation = host.target["identity"]["operation"]
        need(re.fullmatch("[a-f0-9]{32}",operation),"invalid project operation")
        inventory = any(not absent(path) for name in ("sbi-inventory-"+operation,"sbi-changes-"+operation) for path in (
            Path("/var/lib")/name, Path("/run")/(name+".sock"),
            Path("/etc/systemd/system")/(name+".socket"),Path("/etc/systemd/system")/(name+"@.service")))
    if action=="status":
        value=host.journal
        return dict(phase=value.get("phase","new"),updated=value.get("at"),release=host.release["commit"],
                    identity=value.get("identity"),deployment=host.kind,
                    **({"projectWorker":"detected-unverified"} if inventory else {}))
    need(not inventory,"project Worker detected: use installer_worker verify or revoke and restore it first")
    if host.kind=="compose":
        from installer_compose import Compose as Backend
    else:
        from installer_standard import Standard as Backend
    service=Backend(host)
    if action=="audit-standard":
        need(host.kind=="standard","service audit requires a K3s project Manager")
        return service.audit()
    if action in ("point-plan","capture-point"):
        from installer_recovery import capture_r2
        return capture_r2(host,service,approval)
    if host.kind=="compose" and action in ("plan","repair-history") and not host.journal:
        from installer_history import history
        need(hmac.compare_digest(host.master,service.env["MASTER_ENCRYPTION_KEY"].encode()),
             "configured and escrowed master keys disagree")
        review=history(service,host.manifest,host.profile,approval=approval,optional=action=="plan")
        if review is not None:
            return review
    need(action!="repair-history","history repair requires the original local Compose Manager")
    if action in ("recover-plan","recover"):
        return recover(host,service,approval)
    if action in ("plan","rollback-plan"):
        return plan(host,service,action=="rollback-plan")
    if action=="verify":
        need(host.journal.get("phase") in ("ready","released","rolled-back"),"no completed launch")
        candidate=host.journal["phase"]!="rolled-back"
        schema=68 if candidate else 64
        service.check(candidate,held=False)
        host.check_recovery(time.time(),False)
        evidence,runtime=observe(host,service,service.db,schema)
        need(evidence==host.journal["identity"] and
             service.describe()==(host.journal.get("active") or host.journal["candidate"]),
             "service or project changed since activation")
        return dict(verified=True,schema=schema,runtime=runtime,identity=evidence)
    if action=="apply":
        need(not host.journal and approval,"expected a new, approved Installer operation")
        def abort():
            host.journal = host.read()
            if host.journal["phase"] in ("held","released","ready"):
                return finish_candidate(host,service,approval)
            recover(host,service,interrupted_approval=approval)
            raise Stop("Installer interrupted, previous installation restored and verified")
        return supervised_switch(lambda:run_switch(host,service,False,approval),abort)
    return run_switch(host,service,action=="rollback",approval)


def main():
    parser=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("action",choices=("audit-compose","audit-standard","audit-escrow-source","history-plan","repair-history","point-plan","capture-point","scope","plan","apply","status","verify","rollback-plan","rollback",
                                         "recover-plan","recover"))
    parser.add_argument("--profile",type=Path,required=True)
    parser.add_argument("--manifest",required=True,help="Trusted SHA256 of SHA256SUMS")
    parser.add_argument("--approve")
    args=parser.parse_args()
    applying=args.action in ("apply","rollback","recover","repair-history","capture-point")
    need(sys.flags.isolated and sys.dont_write_bytecode and os.geteuid()==0 and sys.platform=="linux",
         "run on the local Linux host as root with python3 -IB")
    need(applying==(args.approve is not None),"review the plan and provide its approval for a change")
    os.umask(0o077)
    os.environ.clear()
    os.environ.update(PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",HOME="/root",LC_ALL="C")
    if args.action in ("audit-compose","audit-escrow-source","history-plan","repair-history"):
        from installer_host import decode
        from installer_compose import audit_compose, survey_service
        from installer_history import history
        kit=HERE.parents[1]
        verify_kit(kit,args.manifest)
        target=decode(trusted(args.profile,private=True).read_bytes())
        if args.action=="audit-escrow-source":
            from installer_history import audit_escrow_source
            pin=target.pop("historyScope",None)
            print(encode(audit_escrow_source(survey_service(kit,target),pin)).decode())
            return
        if args.action=="audit-compose":
            report=audit_compose(kit,target)
            print(encode(report).decode())
            need("history" not in report,"detached history requires history-plan and separate repair-history approval")
            need(all("blocked" not in item for item in report["projects"].values()),"project survey failed")
            return
        if args.action=="history-plan" or "project" in target:
            with serialized() if applying else contextlib.nullcontext():
                service=survey_service(kit,target)
                print(encode(history(service,args.manifest,args.profile,approval=args.approve)).decode())
            return
    with serialized() if applying else contextlib.nullcontext():
        host=Host(HERE.parents[1],args.manifest,args.profile)
        print(encode(execute(host,args.action,args.approve)).decode())


if __name__=="__main__":
    try:
        main()
    except Stop as err:
        print("STOP:",err,file=sys.stderr)
        sys.exit(1)
    except Exception as err:
        # No exception text: subprocess arguments, K8s objects and environment
        # contents may include credentials. Do not retry an ambiguous write.
        print("STOP: incomplete or conflicting evidence ("+type(err).__name__+"). Check status.",file=sys.stderr)
        sys.exit(1)

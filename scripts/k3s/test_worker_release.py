"""Exercise an in-place protocol-2 upgrade without a production cluster."""
from contextlib import ExitStack
from pathlib import Path
from types import SimpleNamespace
import os
import fcntl
import signal
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_host as ih
import worker_realtime as realtime
import worker_release as release
from worker_release import guard, ledger, units, upgrade, worker


class Release(unittest.TestCase):
    def test_supervisor_compensates_only_its_interrupted_child(self):
        recover = Mock(return_value="recovered")
        self.assertEqual(upgrade.supervised_switch(lambda:dict(ok=True),recover),dict(ok=True))
        def conflict():
            raise ih.Stop("identity changed")
        with self.assertRaisesRegex(ih.Stop,"identity changed"):
            upgrade.supervised_switch(conflict,recover)
        recover.assert_not_called()
        def interrupt():
            raise InterruptedError
        self.assertEqual(upgrade.supervised_switch(interrupt,recover),"recovered")
        recover.assert_called_once()

    def test_release_lease_conflicts_and_replacement(self):
        pin = "b"*64
        h = SimpleNamespace(journal=dict(phase="ready",pin=pin))
        with tempfile.TemporaryDirectory() as root, patch.object(units,"DATA",Path(root)):
            gate = Path(root)/("upgrade-"+pin+".release")
            ih.publish(gate,pin.encode(),0o444)
            with gate.open("rb") as reader:
                with worker.release_lease(h):
                    with self.assertRaises(BlockingIOError):
                        fcntl.flock(reader,fcntl.LOCK_SH|fcntl.LOCK_NB)
                fcntl.flock(reader,fcntl.LOCK_SH|fcntl.LOCK_NB)
                with patch.object(worker.time,"monotonic",side_effect=[0,31]),self.assertRaises(ih.Stop):
                    with worker.release_lease(h):
                        self.fail("entered maintenance with active request")
            with self.assertRaisesRegex(ih.Stop,"replaced"):
                with worker.release_lease(h):
                    gate.rename(gate.with_suffix(".old"))
                    ih.publish(gate,pin.encode(),0o444)

    def test_supervised_stop_restarts_source_only_with_exact_receipts(self):
        for phase in ("auto-closed","auto-started","auto-drift"):
            with self.subTest(phase=phase):
                self.exercise(phase)

    def test_old_or_mismatched_drill_is_not_a_new_baseline(self):
        active = dict(assets="a"*64,functions="f"*64)
        evidence = {}
        report = dict(docker=dict(evidence=evidence))
        with patch.object(release.recovery,"receipt",return_value=report), \
             patch.object(release.recovery,"joint",return_value="seal") as joint:
            for value in (None,"b"*64,"a"*64):
                if value:
                    evidence["assetsSHA256"] = value
                if value==active["assets"]:
                    self.assertEqual(release.check_point(dict(system="1"),{},active,fresh=True),"seal")
                else:
                    with self.assertRaises(ih.Stop):
                        release.check_point(dict(system="1"),{},active,fresh=True)
                self.assertEqual(joint.call_args.args[-2:],(True,dict(system="1",functionsSHA256="f"*64)))

    def test_only_timer_lock_contention_is_deferred(self):
        with tempfile.TemporaryDirectory() as root, patch.object(guard,"trusted"), \
             patch.object(realtime,"recover") as recover, patch("builtins.print"):
            files = guard.Files("a"*32)
            files.home = Path(root)
            lock = files.lock(True)
            try:
                self.assertIsNone(realtime.run(files,"x",automatic=True))
                with patch.object(realtime,"candidate",return_value=("a","b","c","d")):
                    self.assertIsNone(realtime.run(files,"x",automatic=True))
                with self.assertRaises(BlockingIOError):
                    realtime.run(files,"x")
            finally:
                os.close(lock)
            with patch.object(files,"read_scope",side_effect=BlockingIOError), self.assertRaises(BlockingIOError):
                realtime.run(files,"x",automatic=True)
            recover.assert_not_called()

    def test_only_one_exiting_oneshot_can_drain(self):
        files = guard.Files("a"*32)
        scope = dict(protocol=2)
        idle = dict(InvocationID="f"*32,ActiveState="inactive",MainPID="0",Job="",Result="success",ExecMainStatus="0")
        starting = dict(idle,ActiveState="activating",SubState="start",MainPID="34")
        socket = dict(InvocationID="1"*32,ActiveState="active",SubState="listening",
                      NAccepted="2",NConnections="0",Result="success",Job="")
        for steps,ok in (([starting,idle],True),([starting,dict(idle,ActiveState="failed",Result="exit-code",ExecMainStatus="1",ExecMainStartTimestampMonotonic="11")],True),
                         ([dict(idle,ActiveState="failed",Result="exit-code",ExecMainStatus="1",
                                ExecMainStartTimestampMonotonic="9")],False),
                         ([dict(idle,ActiveState="failed",Result="timeout")],False),
                         ([starting,dict(idle,InvocationID="b"*32)],False),([dict(idle,Job="42")],False),
                         ([dict(starting,ActiveState="active")],False),([starting],False)):
            with self.subTest(steps=steps),patch.object(release.time,"sleep"), \
                 patch.object(release.time,"monotonic",side_effect=[0,5 if len(steps)==1 else 1]), \
                 patch.object(release,"show",side_effect=[socket,socket,*steps,socket,socket]):
                if ok:
                    release.inactive(files,scope,10)
                else:
                    with self.assertRaises(ih.Stop):
                        release.inactive(files,scope,10)
        for steps in ([dict(socket,NConnections="1")],[socket,socket,idle,dict(socket,NAccepted="3"),socket]):
            with patch.object(release,"show",side_effect=steps),self.assertRaises(ih.Stop):
                release.inactive(files,scope,10)

    def test_switched_timer_needs_fresh_exit_under_our_lock(self):
        old = dict(ActiveState="failed",Result="exit-code",ExecMainStatus="1",
                   ExecMainStartTimestampMonotonic="9")
        fresh = dict(old,ActiveState="inactive",Result="success",ExecMainStatus="0",
                     ExecMainStartTimestampMonotonic="12")
        with patch.object(release,"show",side_effect=[old,fresh,old]), \
             patch.object(release.time,"monotonic",side_effect=[1,80]),patch.object(release.time,"sleep"), \
             patch.object(release,"listeners",return_value={}),patch.object(release,"inactive",return_value={}), \
             patch.object(units,"prop",return_value="success"):
            files = guard.Files("1"*32)
            release.wait_for_tick(files,{}, {},10)
            with self.assertRaisesRegex(ih.Stop,"missing fresh"):
                release.wait_for_tick(files,{}, {},10)

    def test_wait_for_exec_but_never_retry_a_conflicting_peer(self):
        first = dict(ActiveState="active",SubState="running",Result="success",
                     MainPID="42",Job="",InvocationID="f"*32)
        peer = ("42",998,"f"*32)
        scope = dict(kit="/opt/new")
        with patch.object(release,"manager_state",return_value=first) as state, \
             patch.object(release,"trusted",side_effect=lambda p:p), \
             patch.object(Path,"stat",return_value=Mock()),patch.object(release.time,"sleep"), \
             patch.object(os.path,"samestat",side_effect=[False,True,True]) as same, \
             patch.object(guard,"manager_peer",return_value=peer) as check:
            self.assertEqual(release.launched_peer(scope),peer)
            check.assert_called_once_with(scope)
            same.side_effect = [False,True]
            state.side_effect = [first,dict(first,MainPID="9")]
            with self.assertRaisesRegex(ih.Stop,"launcher"):
                release.launched_peer(scope)
            check.assert_called_once()
            state.side_effect = None
            same.side_effect = [True]
            check.side_effect = ih.Stop("wrong binary")
            with self.assertRaisesRegex(ih.Stop,"wrong binary"):
                release.launched_peer(scope)
            self.assertEqual(check.call_count,2)

    def test_resume_interrupted_stop_with_fresh_approval(self):
        self.exercise("stopped")

    def test_resume_switched_and_started(self):
        for phase in ("switched","started","attest"):
            with self.subTest(phase=phase):
                self.exercise(phase)

    def test_verified_rollback_and_conflict_stop(self):
        for phase in ("hangup","failed","unhealthy","conflict"):
            with self.subTest(phase=phase):
                self.exercise(phase)

    def test_preserve_history_and_revoke_after_exchange(self):
        self.exercise("normal")

    def test_dedicated_migration_resume_conflict_and_rollback(self):
        for phase in ("normal","control-stopped","control-started","guard-drift",
                      "control-rejected","unhealthy","control-conflict","auto-control-started"):
            with self.subTest(phase=phase):
                self.exercise(phase,dedicated=True)

    def test_witness_handoff_preserves_signed_grants_and_history(self):
        self.exercise("normal",dedicated=True,adopt=True)

    def test_only_three_scope_arguments_may_change(self):
        files=guard.Files("b"*32,kit=Path("/opt/example"))
        pair=dict(protocol=2,realtimeRecovery=1,gid=301)
        joined=dict(pair,witness={"uid":"example"})
        def units_for(scope):
            return {worker.SYSTEM/k:v for k,v in files.definitions(scope).items()}
        a,b=units_for(pair),units_for(joined)
        release.verify_repin(files,ih.digest(pair),ih.digest(joined),a,b)
        for name in (files.listener,files.service,files.recovery+".timer",files.recovery+".service"):
            changed=b.copy()
            changed[worker.SYSTEM/name]+=b"\n"
            with self.assertRaisesRegex(ih.Stop,"unexpected service changes"):
                release.verify_repin(files,ih.digest(pair),ih.digest(joined),a,changed)

    def test_maintenance_verifier_never_replaces_deployed_worker(self):
        from contextlib import nullcontext
        args=SimpleNamespace(current_kit=Path("/opt/running"),current_manifest="running",current_scope="pin",
                installed_kit=Path("/opt/installed"),installed_manifest="original",profile="profile",
                recovery_profile="recovery",recovery_sha256="seal",operation="b"*32,manifest="tool",
                action="upgrade",topology_only=True,witness_uid="candidate")
        host=Mock(kind="standard",target={"identity":{"operation":args.operation}})
        with patch.object(release,"verify_kit",return_value=dict(projectControl=1,workerRelease=1,realtimeRecovery=1)), \
             patch.object(release,"Host",return_value=host), patch.object(worker,"release_lease",return_value=nullcontext()), \
             patch.object(guard.Files,"lock",side_effect=lambda _:os.open(os.devnull,os.O_RDONLY)), \
             patch.object(release,"handoff") as exchange:
            release.run(args)
            _,old,new,request=exchange.call_args.args
            self.assertEqual((old.kit,new.kit),(args.current_kit,args.current_kit))
            self.assertEqual((request.manifest,request.topology_verifier),("running","tool"))
            for change in (dict(witness_uid=None),dict(interrupted_kit=Path("/opt/other")),dict(current_kit=worker.KIT)):
                with self.assertRaises(ih.Stop):
                    release.run(SimpleNamespace(**{**vars(args),**change}))
            exchange.assert_called_once()

    def test_same_kit_after_signed_dedicated_upgrade(self):
        for stage in ("normal","control-stopped","started"):
            with self.subTest(stage=stage):
                self.exercise("normal",dedicated=True,same_stage=stage)

    def exercise(self,phase,dedicated=False,adopt=False,same_stage=None,*,lab=None):
        # Use real grants, change MACs, scope and unit bytes. Substitute the
        # host trust boundary, live probes, Linux service manager and renameat2.
        with ExitStack() as stack:
            root = Path(stack.enter_context(tempfile.TemporaryDirectory())).resolve()
            def replace(module,name,**kw):
                return stack.enter_context(patch.object(module,name,**kw))
            for module in (release,ledger,guard,units,worker,release.controls):
                replace(module,"trusted",side_effect=lambda p,**kw:Path(p))
            replace(guard,"file_sha",return_value="machine")
            replace(worker,"SYSTEM",new=root)
            op = lab["target"]["identity"]["operation"] if lab else "b"*32
            old,new = [guard.Files(op,kit=Path("/opt")/name) for name in ("old","new")]
            for f in (old,new):
                f.home,f.scope,f.current = root,root/"scope.json",root/"current.json"
                replace(f,"verify_files",side_effect=lambda scope: [
                    self.assertEqual((root/n).read_bytes(),data)
                    for n,data in (new if scope["kit"]==str(new.kit) else old).definitions(scope).items()])
            ledger.initialize(old)
            h = Mock(binding="host",target=lab["target"] if lab else dict(identity=dict(operation=op)),kit=Path("/opt/base"),manifest="original")
            h.mac.side_effect = lambda record:ledger.signature(b"key",b"host",record)
            base = dict(configuration="read-only",workerLimits=False,revision=1,assets="before",functionsSHA256="before",synchronous=1,automatic=False)
            runtime = dict(base,revision=2,assets="after",functionsSHA256="after")
            if lab:
                self.assertTrue(dedicated and same_stage=="normal" and not adopt)
                runtime.update(assets=lab["assets"],functionsSHA256=lab["functions"])
            if adopt or same_stage:
                proof = dict(lab["change"],records={}) if lab else dict(origin="pair",journal="protected",records={},node=dict(uid="witness"))
                base.update(journal=proof["origin"],records={})
                runtime.update(journal=proof["origin"],records={})
                if adopt:
                    runtime.update(journal="protected",automatic=True,records={})
                if not lab:
                    replace(release,"witness_transition",return_value=proof)
            report = dict(schema=68,binding="shop")
            h.inspect.return_value = report
            h.journal = dict(review=dict(runtime=base),identity=ih.digest([upgrade.equivalent(report),base]),pin="gate")
            h.read.return_value = h.journal
            ih.publish(root/"installer-original.json",b"receipt")
            def make(f,h,original,service,runtime,manifest):
                result = dict(protocol=2,realtimeRecovery=1,kit=str(f.kit),manifest=manifest,source=h.binding,
                            gid=301,target=h.target,machine="machine",baseRuntime=base,receipt=ih.sha(b"receipt"),
                            revision=1,assets="before",functions="before")
                if adopt or same_stage:
                    result["journal"]=proof["origin"]
                if dedicated and f is new:
                    result["projectControl"] = service.control
                return result
            scope = dict(make(old,h,None,None,base,"old"),projection="initial")
            pin = ih.digest(scope)
            before = dict(source="source",candidate=True,services={units.MANAGER:"a"*32,"server":"d"*32},records={})
            h.journal["active"] = before
            after = dict(before,services=dict(before["services"],**{units.MANAGER:"c"*32}))
            ih.publish(old.scope,ih.encode(scope))
            ih.publish(root/"activation.json",ih.encode(dict(active=before,scope=pin,identity=h.journal["identity"])))
            ih.publish(root/"ready",pin.encode())
            ev = None
            grants = [("install",None),("versions",None),("grant",["deploy"])]
            if lab:
                import worker_inventory
                grants.append(("grant",sorted(worker_inventory.WRITES)))
            for action,allow in grants:
                extra = {}
                if lab and allow and len(allow)>1:
                    gateway = root/"gateway"
                    ih.publish(gateway,b"lab gateway")
                    extra = dict(budget=dict(parallelism=1,totalMs=65000,idleMs=65000),
                                 gateway=dict(file=str(gateway),sha256="machine"))
                ev = worker.record(old,pin,ev,worker.plan(action,op,pin,{},None,allow,**extra))
            if lab:
                self.assertEqual((ev["revision"],len(ev["permissions"])),(4,22))
            log = ledger.Ledger(old,scope)
            item = dict(metadata=dict(uid="uid"))
            log.begin(dict(kind="enableDispatcher",head=pin,source="config",references={"original":"pin"}),"ok")
            log.prepare(item)
            log.finish(dict(revision=2,assets=runtime["assets"],functions=runtime["functionsSHA256"],projection="confirmed"),
                       dict(configUID="uid",source=ih.digest(item)))
            previous = ledger.Ledger(old,scope)
            preserved = [old.current,root/"issuer",*root.glob("[0-9].json"),*(root/"changes").iterdir()]
            checks = {p:ih.file_sha(p) for p in preserved}
            path = root/"override.conf"
            source,target = Mock(),Mock()
            db = root/"catalog"
            ih.publish(db,b"same catalog")
            for service,active,content in ((source,before,b"old"),(target,after,b"new")):
                service.layout.root = service.control = None
                service.host,service.db,service.base = h,db,"source"
                service.names = [units.MANAGER,"server"]
                service.services = {units.MANAGER:Mock(path=path)}
                service.services[units.MANAGER].content.return_value = content
                service.describe.return_value = active
                service.snapshot.return_value = dict(before["services"],**{units.MANAGER:None})
                service.local_records.return_value = {}
                service.runtime.return_value = runtime
            if dedicated:
                layout = SimpleNamespace(root=root,servers="server",guard="guard",socket="listener",
                                         control=root/"controller.sock")
                layout.control.touch()
                capability = dict(protocol=1,release="1"*64,features=["lifecycle","releases","realtime","envoy"])
                second = False
                accepted = [13]
                instance = dict(invocation="d"*32,since="51",pid="50")
                initial = instance.copy()
                node = dict(ActiveState="active",MainPID="50",InvocationID=instance["invocation"],Result="success",
                            ActiveEnterTimestampMonotonic="51",InactiveEnterTimestampMonotonic="0",
                            SubState="running",Job="",NRestarts="0")
                for service,version in ((source,"old"),(target,"new")):
                    service.layout = layout
                    service.names = [units.MANAGER,"server","guard"]
                    for name in ("server","guard"):
                        unit = service.services[name] = Mock(path=root/(name+".conf"))
                        unit.content.return_value = (name+version).encode()
                    service.snapshot.side_effect = lambda candidate,running: {
                        units.MANAGER:None,"server":instance.get("invocation") if "server" in running else None}
                    service.describe.side_effect = lambda s=service:dict(before,records=s.local_records(),services={
                        units.MANAGER:s.describe.return_value["services"][units.MANAGER],
                        "server":instance.get("invocation")})
                    def inspect(candidate,s=service):
                        if phase=="control-conflict" and s is target:
                            raise ih.Stop("capability conflict")
                        accepted[0] += 6
                    service.status.side_effect = inspect
                target.bind_control.side_effect = lambda:setattr(target,"control",capability)
                replace(release.controls,"listener",side_effect=lambda layout:(["e"*32,10,100],accepted[0]))
                replace(release.controls,"live",side_effect=lambda service:instance.copy())
                replace(release.controls,"state",side_effect=lambda layout:node.copy())

                def server_job(action):
                    if action=="stop":
                        layout.control.unlink()
                        node.update(ActiveState="inactive",MainPID="0",SubState="dead",
                                    InactiveEnterTimestampMonotonic=str(int(instance["since"])+1))
                        instance.clear()
                        if phase=="guard-drift":
                            accepted[0]+=1
                        return
                    self.assertEqual(action,"start")
                    version = path.read_bytes().decode()
                    for name in ("server","guard"):
                        self.assertEqual((root/(name+".conf")).read_bytes(),(name+version).encode())
                    if version=="new" and phase=="control-rejected":
                        raise ih.Stop("candidate start refused")
                    instance.update(invocation=("7" if second else "8" if version=="new" else "9")*32,pid="61",
                                    since=str(int(node["InactiveEnterTimestampMonotonic"])+1))
                    node.update(ActiveState="active",MainPID="61",InvocationID=instance["invocation"],
                                ActiveEnterTimestampMonotonic=instance["since"],SubState="running")
                    layout.control.touch()
            for p,raw in release.definitions(old,scope,source).items():
                ih.publish(p,raw)
            local_records = release.standard.Standard.local_records
            replace(release.standard,"Standard",side_effect=lambda h,inventory_kit=None:
                    target if inventory_kit==new.kit else source)
            replace(worker,"make_scope",side_effect=make)
            replace(worker,"check_launch")
            def check_ready(h,s,current):
                if s==target and phase=="unhealthy":
                    raise release.standard.ManagerUnavailable("unhealthy")
                if s==target and phase=="conflict":
                    raise ih.Stop("wrong identity")
                return s.describe(),runtime
            replace(worker,"check_ready",side_effect=check_ready)
            replace(guard,"manager_peer",side_effect=lambda s:("24",202,
                    (target if s["kit"]==str(new.kit) else source).describe()["services"][units.MANAGER]))
            replace(guard,"check_inputs")
            replace(guard,"observe")
            writer = replace(release.worker_executor,"check_grant",return_value="evidence")
            if lab:
                import v3_archive
                def private(path,*,directory=False,private=False):
                    path = Path(path)
                    self.assertEqual(path.resolve(strict=True),path)
                    v3_archive._private(path,directory)
                    return path
                # The lab owns its private evidence as the invoking user.
                # Keep the full production report, signature and bundle checks.
                replace(release.recovery,"trusted",side_effect=private)
            else:
                replace(release,"check_point",return_value="proof")
            replace(release,"verify_kit")
            replace(release,"boot_id",return_value="machine-boot")
            state = dict(ActiveState="active",InvocationID="a"*32,ActiveEnterTimestampMonotonic="123",
                         InactiveEnterTimestampMonotonic="0",MainPID="23",SubState="running",Result="success",Job="")
            replace(release,"manager_state",side_effect=lambda:state.copy())
            sockets = {"id":["listener",1]}
            replace(release,"inactive",side_effect=lambda *_:sockets.copy())
            replace(release,"listeners",side_effect=lambda *_:sockets.copy())
            replace(release,"wait_for_tick")
            replace(release,"launched_peer",side_effect=lambda binding:guard.manager_peer(binding))
            jobs = [dict(_BOOT_ID="machineboot",_PID="1",_UID="0",_COMM="systemd",UNIT=units.MANAGER,
                         INVOCATION_ID=inv,JOB_RESULT="done",JOB_TYPE=action,JOB_ID=str(i),
                         __MONOTONIC_TIMESTAMP=str(124+i))
                    for i,(inv,action) in enumerate((("a"*32,"stop"),("c"*32,"start")))]
            def journal(*args,**kw):
                return b"\n".join(ih.encode(job) for job in jobs)
            replace(release,"command",side_effect=journal)
            launch = dict(ExecMainPID="24",ExecMainStartTimestampMonotonic="125",NRestarts="0")
            replace(release,"show",return_value=launch)
            replace(units,"idle_guard")
            interrupted = False
            def control(action,*args):
                nonlocal interrupted
                if dedicated and args==("server",):
                    return server_job(action)
                if action=="stop":
                    if phase=="hangup":
                        signal.raise_signal(signal.SIGHUP)
                    state.update(ActiveState="inactive",MainPID="0",SubState="dead",
                                 InactiveEnterTimestampMonotonic=str(int(state["ActiveEnterTimestampMonotonic"])+1))
                if action=="start":
                    if path.read_bytes()==b"new":
                        if phase=="failed":
                            raise ih.Stop("systemd start rejected")
                        if phase=="switched" and not interrupted:
                            interrupted = True
                            raise KeyboardInterrupt
                        instance = ("b" if dedicated and second else "c")*32
                        if dedicated and second:
                            target.describe.return_value = dict(before,services={units.MANAGER:instance})
                    else:
                        instance = "f"*32
                        source.describe.return_value = dict(before,services=dict(before["services"],**{units.MANAGER:instance}))
                    state.update(ActiveState="active",InvocationID=instance,ActiveEnterTimestampMonotonic="125",
                                 SubState="running",MainPID="24")
            system = replace(units,"system",side_effect=control)
            def crash(saved,data,*args):
                if phase=="attest" and saved.name=="started.json":
                    raise KeyboardInterrupt
                ih.publish(saved,data,*args)
                if phase.startswith("auto-") and saved.name=={"auto-started":"started.json",
                        "auto-control-started":"control-started.json"}.get(phase,"stopped.json"):
                    if phase=="auto-drift":
                        db.write_bytes(b"replaced")
                    raise InterruptedError
                if saved.name==phase+".json":
                    raise KeyboardInterrupt
            ih.publish(root/"catalog.worker.lock",b"")
            def swap(a,b):
                os.rename(a,root/"tmp")
                os.rename(b,a)
                os.rename(root/"tmp",b)
            if sys.platform!="linux":
                replace(upgrade,"atomic_swap",side_effect=swap)
            cfg = root/"recovery.json"
            ih.publish(cfg,ih.encode(lab["receipt"]) if lab else b"{}")
            args = SimpleNamespace(current_manifest="old",manifest="new",current_scope=pin,approve=None,
                                   recovery_profile=cfg,recovery_sha256=ih.file_sha(cfg))
            if adopt:
                args.witness_uid="witness"
            plan = release.handoff(h,old,new,args)
            self.assertEqual(writer.call_args.kwargs["retained"],not adopt)
            if adopt:
                self.assertTrue(release.witness_transition.call_args.kwargs["require_pair"])
            args.approve = plan["approval"]
            writer.return_value = "drift"
            with self.assertRaisesRegex(ih.Stop,"expired plan"):
                release.handoff(h,old,new,args)
            system.assert_not_called()
            writer.return_value = "evidence"
            folder = root/("release-"+plan["scope"])
            if dedicated:
                self.assertEqual(plan["projectControl"],capability)
            if phase in ("control-conflict","guard-drift"):
                with self.assertRaisesRegex(ih.Stop,"capability conflict|guard changed"):
                    release.handoff(h,old,new,args)
                self.assertEqual(old.read_scope(pin),scope)
                self.assertFalse((folder/"rollback.json").exists())
                self.assertEqual(system.call_args.args,("start","server") if phase=="control-conflict" else ("stop","server"))
                return
            if phase.startswith("auto-"):
                def supervise(apply,abort):
                    try:
                        return apply()
                    except InterruptedError:
                        return abort()
                with patch.object(upgrade,"supervised_switch",side_effect=supervise), \
                     patch.object(release,"publish",side_effect=crash):
                    if phase=="auto-started":
                        self.assertTrue(release.handoff(h,old,new,args,supervised=True)["verified"])
                        self.assertEqual([c.args[0] for c in system.call_args_list],["stop","daemon-reload","start"])
                    else:
                        message = "stop changed" if phase=="auto-drift" else "restored and verified"
                        with self.assertRaisesRegex(ih.Stop,message):
                            release.handoff(h,old,new,args,supervised=True)
                        expected = ["stop"] if phase=="auto-drift" else ["stop","start"]
                        if dedicated:
                            expected = ["stop","stop","daemon-reload","start","stop","daemon-reload","start","start"]
                        self.assertEqual([c.args[0] for c in system.call_args_list],expected)
                        self.assertEqual(old.read_scope(pin),scope)
                return
            if phase=="conflict":
                with self.assertRaisesRegex(ih.Stop,"wrong identity"):
                    release.handoff(h,old,new,args)
                self.assertEqual(path.read_bytes(),b"new")
                self.assertEqual(old.read_scope(pin),scope)
                self.assertEqual(len(system.call_args_list),3)
                return
            if phase in ("hangup","failed","unhealthy","control-rejected"):
                with self.assertRaisesRegex(ih.Stop,"restored and verified"):
                    release.handoff(h,old,new,args)
                self.assertEqual(path.read_bytes(),b"old")
                self.assertEqual(old.read_scope(pin),scope)
                self.assertEqual(old.access(pin),ev)
                self.assertEqual(old.confirmed(pin)["active"]["services"][units.MANAGER],"f"*32)
                self.assertTrue((folder/"rollback.json").is_file())
                if dedicated:
                    self.assertEqual(instance["invocation"],"9"*32)
                    self.assertEqual((root/"guard.conf").read_bytes(),b"guardold")
                    self.assertEqual(set(old.confirmed(pin)),{"active","identity","scope"})
                    release.controls.verify_activation(h,old,scope,old.confirmed(pin),source)
                    self.assertEqual(release.registered(h,old,"old",pin)[0],scope)
                    (folder/"rollback.json").write_bytes(b'{"record":{}}')
                    with self.assertRaises(ih.Stop):
                        release.registered(h,old,"old",pin)
                self.assertEqual({p:ih.file_sha(p) for p in preserved},checks)
                self.assertEqual(db.read_bytes(),b"same catalog")
                return
            if phase!="normal":
                with patch.object(release,"publish",side_effect=crash),self.assertRaises(KeyboardInterrupt):
                    release.handoff(h,old,new,args)
                existing = ih.file_sha(folder/"handoff.json")
                with self.assertRaisesRegex(ih.Stop,"existing handoff"):
                    release.handoff(h,old,new,args)
                args.action = "resume-upgrade"
                if phase=="attest":
                    args.attest_invocation = "b"*32
                    with self.assertRaisesRegex(ih.Stop,"wrong interrupted"):
                        release.handoff(h,old,new,args)
                    args.attest_invocation = "c"*32
                    jobs.append(jobs[-1])
                    with self.assertRaisesRegex(ih.Stop,"ambiguous"):
                        release.handoff(h,old,new,args)
                    jobs.pop()
                    launch["NRestarts"] = "1"
                    with self.assertRaisesRegex(ih.Stop,"different Manager start"):
                        release.handoff(h,old,new,args)
                    launch["NRestarts"] = "0"
                    self.assertFalse((folder/"started.json").exists())
                with self.assertRaisesRegex(ih.Stop,"expired plan"):
                    release.handoff(h,old,new,args)
                args.approve = None
                fresh = release.handoff(h,old,new,args)
                self.assertEqual(fresh["unitsSwitched"],phase not in ("stopped","control-stopped"))
                self.assertEqual(fresh["managerRunning"],phase in ("attest","started"))
                args.approve = fresh["approval"]
                calls = system.call_count
                if phase=="attest":
                    self.assertEqual(fresh["invocation"],"c"*32)
                    jobs[-1]["JOB_ID"] = "9"
                    with self.assertRaisesRegex(ih.Stop,"expired plan"):
                        release.handoff(h,old,new,args)
                    jobs[-1]["JOB_ID"] = "1"
                    self.assertFalse((folder/"started.json").exists())
                sockets["id"] = ["listener",2]
                with self.assertRaisesRegex(ih.Stop,"listener"):
                    release.handoff(h,old,new,args)
                sockets["id"] = ["listener",1]
                if phase=="stopped":
                    db.write_bytes(b"drift")
                    with self.assertRaisesRegex(ih.Stop,"evidence changed"):
                        release.handoff(h,old,new,args)
                    db.write_bytes(b"same catalog")
                writer.return_value = "drift"
                message = "different stopped handoff" if phase in ("attest","started") else "evidence changed"
                if phase in ("control-stopped","control-started"):
                    message = "unrelated project server stop"
                with self.assertRaisesRegex(ih.Stop,message):
                    release.handoff(h,old,new,args)
                writer.return_value = "evidence"
                self.assertEqual(system.call_count,calls)
                self.assertEqual(ih.file_sha(folder/"handoff.json"),existing)
            result = release.handoff(h,old,new,args)
            expected = [("stop",units.MANAGER),("daemon-reload",),("start",units.MANAGER)]
            if dedicated:
                expected = [("stop",units.MANAGER),("stop","server"),("daemon-reload",),
                            ("start","server"),("start",units.MANAGER)]
            if phase=="switched":
                expected.append(("start",units.MANAGER))
            self.assertEqual([c.args for c in system.call_args_list],expected)
            self.assertEqual(result["configurationRevision"],2)
            self.assertFalse(result["newRecoveryRequired"])
            for p,d in checks.items():
                self.assertEqual(ih.file_sha(p),d)
            successor = new.read_scope(result["scope"])
            if adopt:
                self.assertEqual(successor["witness"],proof)
                self.assertEqual(successor["journal"],"protected")
                self.assertEqual(successor["baseRuntime"],base)
            if dedicated:
                self.assertEqual(successor["projectControl"],capability)
                self.assertNotEqual(initial,instance)
                self.assertEqual(new.confirmed(result["scope"])["active"]["services"]["server"],"8"*32)
                self.assertEqual(release.registered(h,new,"new",result["scope"])[0],successor)
                for name in ("control-stopped.json","control-started.json","activation.json"):
                    document = (root if name=="activation.json" else folder)/name
                    raw = document.read_bytes()
                    row = ih.decode(raw)
                    row.get("record",row.get("controlActivation"))["foreign"] = True
                    document.write_bytes(ih.encode(row))
                    with self.assertRaises(ih.Stop):
                        release.registered(h,new,"new",result["scope"])
                    document.write_bytes(raw)
            if same_stage:
                second = True
                system.reset_mock()
                args.current_scope=result["scope"]
                args.current_manifest=args.manifest
                args.topology_verifier="verifier"
                args.approve=None
                with self.assertRaises(ih.Stop):
                    release.handoff(h,new,new,args)
                if lab:
                    import installer_witness_smoke
                    transition = installer_witness_smoke.signed_transition(new,successor,target,lab,local_records)
                    replace(release,"witness_transition",new=transition)
                    proof["records"]=target.local_records()
                args.witness_uid="00000000-0000-0000-0000-000000000001"
                with self.assertRaisesRegex(ih.Stop,"witness or predecessor" if lab else "wrong witness"):
                    release.handoff(h,new,new,args)
                args.witness_uid=proof["node"]["uid"]
                runtime.update(journal=proof["journal"],automatic=True,records=proof["records"])
                same_plan=release.handoff(h,new,new,args)
                self.assertTrue(same_plan["topologyOnly"] and same_plan["automatic"])
                args.approve=same_plan["approval"]
                args.topology_verifier="changed"
                with self.assertRaisesRegex(ih.Stop,"expired plan"):
                    release.handoff(h,new,new,args)
                args.topology_verifier="verifier"
                system.assert_not_called()
                if same_stage!="normal":
                    phase=same_stage
                    with patch.object(release,"publish",side_effect=crash),self.assertRaises(KeyboardInterrupt):
                        release.handoff(h,new,new,args)
                    args.action="resume-upgrade"
                    args.approve=None
                    retry=release.handoff(h,new,new,args)
                    self.assertEqual(retry["unitsSwitched"],phase=="started")
                    args.approve=retry["approval"]
                result=release.handoff(h,new,new,args)
                self.assertEqual([c.args for c in system.call_args_list],
                    [("stop",units.MANAGER),("stop","server"),("daemon-reload",),("start","server"),("start",units.MANAGER)])
                successor=release.registered(h,new,"new",result["scope"])[0]
                self.assertEqual(successor["witness"],proof)
                self.assertEqual({p:ih.file_sha(p) for p in preserved},checks)
                args.current_scope=result["scope"]
                args.approve=None
                with self.assertRaises(ih.Stop):
                    release.handoff(h,new,new,args)
            self.assertEqual(new.access(result["scope"]),ev)
            log = ledger.Ledger(new,successor)
            self.assertEqual(log.current,previous.current)
            self.assertEqual(log.sources,previous.sources)
            with self.assertRaises(ih.Stop):
                log.begin(dict(head=previous.head),"stale")
            with self.assertRaises(ih.Stop):
                ledger.Ledger(new,dict(successor,handoffs=[dict(successor["handoffs"][0],head="bad")]))
            withdrawn = worker.record(new,log.pin,ev,worker.plan("revoke",op,log.pin,{},None))
            self.assertEqual(withdrawn["permissions"],[])
            self.assertEqual(new.access(log.pin),withdrawn)
            receipt = root/("release-"+log.pin)/"handoff.json"
            stopped = receipt.with_name("stopped.json")
            original = stopped.read_bytes()
            edited = ih.decode(original)
            edited["record"]["catalog"] = "other"
            stopped.write_bytes(ih.encode(edited))
            with self.assertRaises(ih.Stop):
                release.verify_handoff(h,new,successor)
            stopped.write_bytes(original)
            doc = ih.decode(receipt.read_bytes())
            doc["record"]["previous"]["manifest"] = "unknown"
            receipt.write_bytes(ih.encode(doc))
            with self.assertRaises(ih.Stop):
                release.verify_handoff(h,new,successor)

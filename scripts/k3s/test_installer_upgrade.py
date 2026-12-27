"""Narrow regression checks. No host services, secrets or cluster required."""
from pathlib import Path
import fcntl
import os
import signal
import sqlite3
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_compose as compose
import installer_host as host
import installer_standard as standard
import installer_units as units
import installer_upgrade as upgrade
import project_worker
import standard_config


class Preflight(unittest.TestCase):
    def test_approval_pins_identity_service_and_direction(self):
        scope=dict(commit="a",service="manager",action="apply",uid="A")
        at=1800000000
        pin=upgrade.token(scope,at)
        self.assertEqual(upgrade.token(scope,at+600,pin),pin)
        for change,delta in [({},601),({},-1),({"action":"rollback"},1),({"uid":"B"},2),
                             ({"service":"other"},1),({"commit":"b"},0)]:
            with self.assertRaises(host.Stop):
                upgrade.token(dict(scope,**change),at+delta,pin)
        with self.assertRaises(host.Stop):
            host.decode(b'{"project":"a","project":"b"}')
        env=host.manager_environment(dict(CLUSTER_PROJECT_BINDING_FILE="/a",LD_PRELOAD="/bad",
                PATH="/bad",MANAGER_RELOCATABLE="1"),Path("/db"))
        self.assertEqual(env,dict(CLUSTER_PROJECT_BINDING_FILE="/a",MANAGER_RELOCATABLE="1",
                                  MANAGER_DATABASE_PATH="/db"))

    def test_two_voters_require_exact_sync_and_disabled_takeover(self):
        health=dict(writer="n1",controller="disabled",quorum="ready",voters=2,
                    sync=1,expected=1,gateway="absent",external="ready")
        standard.health_check(health,"n1")
        for key,value in (("sync",0),("expected",2),("controller","recorded"),("quorum","unknown"),
                          ("voters",3),("writer","n2"),("gateway","degraded"),("external","stale")):
            with self.assertRaises(host.Stop):
                standard.health_check(dict(health,**{key:value}),"n1")

    def test_unit_preserves_args_and_cannot_run_another_script(self):
        argv="/usr/bin/python3 -I -B /opt/sbi/scripts/k3s/project_servers.py --gid ${SBI_MANAGER_GID}"
        new=Path("/opt/k/scripts/k3s/project_servers.py")
        self.assertEqual(units.replace_command(argv,"project_servers",new)[0],
                         argv.replace("/opt/sbi/", "/opt/k/"))
        for bad in (argv.replace("servers","worker"),argv+";sh",argv.replace("-I ","")):
            with self.assertRaises(host.Stop):
                units.replace_command(bad,"project_servers",new)

    def test_native_dropins_leave_identity_and_group_assignments_alone(self):
        deploy=Path(__file__).resolve().parents[2]/"deploy"
        for unit,name in ((units.MANAGER,"manager"),(units.SERVERS,"project_servers"),(units.GUARD,"project_node_guard")):
            original=(deploy/unit).read_text()
            argv,=[k[10:] for k in original.splitlines() if k.startswith("ExecStart=")]
            target=Path("/opt/kit")/("bin/manager" if name=="manager" else "scripts/k3s/"+name+".py")
            entry=units.Unit.__new__(units.Unit)
            entry.new,old=units.replace_command(argv,name,target)
            controls={} if unit!=units.MANAGER else dict(SBI_EXPECT_EXISTING_MANAGER="1",SBI_UPGRADE_GATE="a"*64)
            text=entry.content(controls).decode()
            self.assertIn("ExecStart=\nExecStart="+argv.replace(str(old),str(target))+"\n",text)
            self.assertTrue(all(line.startswith(("[Service]","ExecStart=","Environment=SBI_"))
                                for line in text.splitlines()))
            self.assertNotIn("EnvironmentFile",text)
            self.assertNotIn("Credential",text)

    def test_preserve_permissions_and_worker_config(self):
        cfg=dict(project="ha.k3s-"+"a"*32,readOnly=True,v3View=True,independentApps=True,
                 functionWrite=True,runtimeWrite=True,runtimeRoles=["functions"],name="shop")
        raw=host.encode(cfg)
        overlay=host.sha(raw)+":1:410000:160000"
        self.assertEqual(project_worker.upgrade_config(raw,overlay),dict(cfg,workerBudget={
            "parallelism":1,"totalMs":410000,"idleMs":160000}))
        self.assertEqual(project_worker.upgrade_config(raw,None),cfg)
        with self.assertRaises(ValueError):
            project_worker.upgrade_config(raw+b" ",overlay)
        for conflict in (dict(runtimeRoles=["auth"]), dict(workerBudget={}), dict(runtimeWrite=False),
                         dict(functionWrite=False),dict(readOnly=False)):
            other=host.encode(dict(cfg,**conflict))
            with self.assertRaises(ValueError):
                project_worker.upgrade_config(other,host.sha(other)+":1:410000:160000")
        reader=standard_config.Reader(lambda *args,**kw: self.fail("unexpected kubectl"),cfg)
        with self.assertRaises(ValueError):
            reader.call("patch","deployment/shop-functions")

    def test_compose_only_binary_mount_and_required_environment_delta(self):
        kit=Path("/opt/kit")
        pin="1"*64
        changes=compose.overlay(kit,pin)
        self.assertEqual(set(changes["services"]),{"manager","provisioner"})
        for k,svc in changes["services"].items():
            self.assertEqual(set(svc),{"environment","volumes"})
            volume,=svc["volumes"]
            self.assertTrue(volume["read_only"])
            self.assertFalse(volume["bind"]["create_host_path"])
            c=dict(Config=dict(Env=["SECRET=retained"], Entrypoint=[compose.BIN+k], Cmd=None,
                    User="manager" if k=="manager" else "", Healthcheck={}),
                   Mounts=[],Image="original",NetworkSettings=dict(Networks={"management":{}}),
                   HostConfig=dict(Privileged=False,ReadonlyRootfs=True,CapAdd=[],CapDrop=["ALL"],SecurityOpt=[],
                      RestartPolicy={},NetworkMode="management",ExtraHosts=[],PortBindings={},Tmpfs={}))
            old=compose.fingerprint(c,k,kit,None)
            c["Mounts"]=[dict(Source=volume["source"],Destination=volume["target"],Type="bind",RW=False)]
            c["Config"]["Env"].extend(key+"="+val for key,val in svc["environment"].items())
            self.assertEqual(old,compose.fingerprint(c,k,kit,pin))
            c["Config"]["Env"][0]="SECRET=changed"
            self.assertNotEqual(old,compose.fingerprint(c,k,kit,pin))
            c["Mounts"][0]["RW"]=True
            with self.assertRaises(host.Stop):
                compose.fingerprint(c,k,kit,pin)


class LocalHost(host.Host):
    def __init__(self,root):
        self.journal={}
        self.root=self.kit=root
        self.kind="compose"
        self.release={"commit":"a"*40}
        self.binding="binding"
        self.state=root/"state"
        self.master=b"input-test-key"
        self.manifest="m"

    def inspect(self,db,env,schema):
        conn=sqlite3.connect(db.as_uri()+"?mode=ro",uri=True)
        try:
            actual,=conn.execute("PRAGMA user_version").fetchone()
            row=conn.execute("SELECT data FROM config").fetchone()
        finally:
            conn.close()
        host.need(schema==actual,"wrong schema")
        return dict(mode="standalone",schema=actual,core=host.digest(row))

    def backup(self,db,schema):
        f=self.state/("manager-"+str(schema)+".enc")
        host.publish(f,b"fake test archive")
        return host.file_sha(f)

    def check_recovery(self,now,fresh,runtime=None):
        return "verified-fixture"

    def check_inputs(self):
        pass


class Services:
    names=["test-manager"]
    env={}
    conflict=False
    crash=False
    candidate=False
    running=True
    identity="bound"

    def __init__(self,h):
        self.db=h.root/"manager.db"
        conn=sqlite3.connect(self.db)
        conn.executescript("PRAGMA user_version=64; CREATE TABLE config(data); INSERT INTO config VALUES ('keep');")
        conn.close()
        Path(str(self.db)+".worker.lock").touch()
        self.db.chmod(0o600)
        self.original_hash=host.file_sha(self.db)

    def runtime(self,report):
        return dict(binding=self.identity)

    def describe(self):
        return dict(candidate=self.candidate)

    original=describe

    def check(self,candidate,held):
        host.need(self.candidate==candidate and self.running,"wrong active server")

    def stop(self,reverse):
        self.running=False

    def stage(self,target,original):
        target.mkdir(mode=0o700)
        replica=target/"manager.db"
        replica.write_bytes((original or self.db).read_bytes())
        replica.chmod(0o600)
        conn=sqlite3.connect(replica)
        conn.execute("PRAGMA user_version="+("64" if original else "68"))
        conn.close()

    def frozen(self,reverse):
        host.need(not self.running,"not stopped")

    def activate(self,candidate,pin):
        if self.crash:
            raise host.Stop("simulated power loss")
        self.candidate=candidate
        self.running=True
        if candidate:
            host.publish(upgrade.gate(self,pin,"waiting"),pin.encode())
            if self.conflict:
                self.identity="other"

    def interrupted(self):
        host.need(not self.running,"still running")
        return self.describe()

    def suspend(self,services):
        self.interrupted()

    def restore(self,pin):
        self.running=True


@unittest.skipUnless(sys.platform=="linux","atomic catalog exchange requires Linux")
class AtomicSwitch(unittest.TestCase):
    def setUp(self):
        temp=tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root=Path(temp.name).resolve()
        self.h=LocalHost(root)
        self.s=Services(self.h)
        for target in ("installer_host.trusted","installer_upgrade.trusted"):
            p=patch(target,side_effect=lambda path,**kwargs:Path(path))
            p.start()
            self.addCleanup(p.stop)
        verifier=patch("installer_upgrade.verify_kit")
        verifier.start()
        self.addCleanup(verifier.stop)
        self.approval=upgrade.plan(self.h,self.s,False)["approval"]

    def apply(self):
        return upgrade.run_switch(self.h,self.s,False,self.approval)

    def test_running_catalog_is_pinned_to_the_real_process_and_lease(self):
        with self.s.db.open("rb") as catalog,Path(str(self.s.db)+".worker.lock").open("r+b") as lock:
            with self.assertRaises(host.Stop):
                host.bound_process(self.s.db,os.getpid())
            fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
            host.bound_process(self.s.db,os.getpid())
            catalog.close()
            with self.assertRaises(host.Stop):
                host.bound_process(self.s.db,os.getpid())

    def test_linux_switch_and_rollback(self):
        self.assertEqual(self.apply()["phase"],"ready")
        r=self.h.read()
        self.assertEqual(host.file_sha(upgrade.stage_path(self.s,r["pin"],False)),self.s.original_hash)
        # Real reverse compatibility is covered by test-installer-staging.py.
        with patch("installer_upgrade.command"):
            approval=upgrade.plan(self.h,self.s,True)["approval"]
            self.assertEqual(upgrade.run_switch(self.h,self.s,True,approval)["phase"],"rolled-back")
        self.assertFalse(self.s.candidate)
        self.assertEqual(self.h.inspect(self.s.db,{},64)["core"],host.digest(("keep",)))

    def interrupt_at(self,stage):
        original=self.h.save
        def interrupt(phase,**fields):
            original(phase,**fields)
            if phase==stage:
                raise InterruptedError
        with patch.object(self.h,"save",side_effect=interrupt),self.assertRaises(InterruptedError):
            self.apply()
        self.h.journal=self.h.read()
        self.assertEqual(self.h.journal["phase"],stage)
        return upgrade.gate(self.s,self.h.journal["pin"],"release")

    def test_interrupted_hold_only_releases_the_approved_candidate(self):
        marker=self.interrupt_at("held")
        with patch.object(self.s,"activate") as activate, patch.object(self.s,"stop") as stop:
            for error in ("approval","identity","invocation","ambiguous"):
                with self.subTest(error=error),self.assertRaises(host.Stop):
                    if error=="approval":
                        upgrade.finish_candidate(self.h,self.s,"wrong")
                    elif error=="identity":
                        with patch.object(self.s,"identity","changed"):
                            upgrade.finish_candidate(self.h,self.s,self.approval)
                    elif error=="invocation":
                        with patch.object(self.s,"describe",return_value={"candidate":"other"}):
                            upgrade.finish_candidate(self.h,self.s,self.approval)
                    else:
                        with patch.object(upgrade,"absent",side_effect=lambda p:p!=marker and host.absent(p)):
                            upgrade.finish_candidate(self.h,self.s,self.approval)
                self.assertFalse(marker.exists())
            self.assertEqual(upgrade.finish_candidate(self.h,self.s,self.approval)["phase"],"ready")
            self.assertEqual(marker.read_bytes(),self.h.journal["pin"].encode())
            activate.assert_not_called()
            stop.assert_not_called()

    def test_interrupted_release_never_republishes_marker(self):
        marker=self.interrupt_at("released")
        before=marker.stat()
        with patch.object(upgrade,"publish") as publish, patch.object(self.s,"activate") as activate:
            self.assertEqual(upgrade.finish_candidate(self.h,self.s,self.approval)["phase"],"ready")
            self.assertEqual(upgrade.finish_candidate(self.h,self.s,self.approval)["phase"],"ready")
            activate.assert_not_called()
            publish.assert_not_called()
        self.assertTrue(os.path.samestat(before,marker.stat()))

    def test_supervisor_finishes_the_signed_release_after_child_exit(self):
        marker=self.interrupt_at("held")
        pid=os.getpid()
        def child():
            if os.getpid()==pid:
                raise AssertionError("expected the Installer child")
            save=self.h.save
            def publish_then_exit(phase,**fields):
                save(phase,**fields)
                if phase=="released":
                    os.kill(os.getpid(),signal.SIGKILL)
            with patch.object(self.h,"save",side_effect=publish_then_exit):
                return upgrade.finish_candidate(self.h,self.s,self.approval)
        def recover():
            self.h.journal=self.h.read()
            self.assertEqual(self.h.journal["phase"],"released")
            before=marker.stat()
            with patch.object(upgrade,"publish") as publish:
                result=upgrade.finish_candidate(self.h,self.s,self.approval)
                publish.assert_not_called()
            self.assertTrue(os.path.samestat(before,marker.stat()))
            return result
        with patch.object(self.s,"activate") as activate, patch.object(self.s,"stop") as stop:
            result=upgrade.supervised_switch(child,recover)
        activate.assert_not_called()
        stop.assert_not_called()
        self.assertEqual(result["phase"],"ready")
        self.assertEqual(self.h.read()["phase"],"ready")

    def test_conflict_before_stop_or_on_hold(self):
        self.s.identity="foreign"
        with self.assertRaises(host.Stop):
            self.apply()
        self.assertTrue(self.s.running)
        self.assertFalse(self.h.state.exists())
        self.s.identity="bound"
        self.s.conflict=True
        with self.assertRaises(host.Stop):
            self.apply()
        self.assertEqual(self.h.read()["phase"],"held")
        self.assertFalse(upgrade.gate(self.s,self.h.journal["pin"],"release").exists())
        with self.assertRaises(host.Stop):
            upgrade.plan(self.h,self.s,True)

    def test_unopened_launch_can_be_recovered_only_without_drift(self):
        self.s.crash=True
        with self.assertRaises(host.Stop):
            self.apply()
        self.assertEqual(self.h.read()["phase"],"switched")
        review=upgrade.recover(self.h,self.s)
        self.assertTrue(review["exchange"])
        pending=Path(str(self.s.db)+"-wal")
        pending.write_bytes(b"do not discard")
        with self.assertRaises(host.Stop):
            upgrade.recover(self.h,self.s,review["approval"])
        self.assertEqual(pending.read_bytes(),b"do not discard")
        pending.unlink()
        self.assertEqual(upgrade.recover(self.h,self.s,review["approval"])["phase"],"rolled-back")
        self.assertEqual(host.file_sha(self.s.db),self.s.original_hash)

    def test_tampered_journal_stops_recovery(self):
        self.apply()
        path=self.h.state/"receipt.json"
        raw=host.decode(path.read_bytes())
        raw["record"]["phase"]="switched"
        path.write_bytes(host.encode(raw))
        with self.assertRaises(host.Stop):
            self.h.read()


if __name__=="__main__":
    unittest.main()

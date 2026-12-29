"""Installer legacy source, health and recovery admission. No production inputs."""
import copy
from datetime import datetime,timezone
import os
from pathlib import Path
import secrets
import sqlite3
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import installer_compose as compose
import installer_source as source
import installer_host as host
import installer_recovery as recovery
import installer_preserve as preserve

NOW=1800000000


def stamp(t):
    return datetime.fromtimestamp(t,timezone.utc).isoformat()


def project():
    flags={k: k=="database" for k in ("database","auth","gateway","rest","studio","postgresMeta","realtime",
           "storage","imgproxy","functions","supavisor","logs","vector","directDb")}
    req=dict(slug="shop",status="RUNNING",health="UNHEALTHY",services=flags,updatedAt=stamp(NOW-60))
    state=dict(Status="running",Running=True,Pid=34,Paused=False,StartedAt=stamp(NOW-600),FinishedAt="",ExitCode=0,
            Health=dict(Status="healthy",FailingStreak=0,Log=[dict(ExitCode=0,End=stamp(NOW-3))]))
    db=dict(Id="db1",Image="sha256:db",Mounts=[],RestartCount=1,State=state,Config=dict(Labels={},Healthcheck=dict(Interval=3_000_000_000)))
    return req,dict(db=db)


class Legacy(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root=Path(self.tmp.name).resolve()
        self.env=self.root/"old"/".env"
        self.env.parent.mkdir()
        self.env.write_text("SITE=example.test\n")
        self.env.chmod(0o600)
        self.file=self.root/"version"/"docker-compose.yml"
        self.file.parent.mkdir()
        self.file.write_text("services: {}\n")
        self.current={}
        for name in source.NAMES:
            labels={source.LABEL+"project.working_dir":str(self.file.parent),
                    source.LABEL+"project.config_files":str(self.file),source.ENV_FILE:str(self.env)}
            self.current[name]={"Config":{"Image":"supabase-"+name+":v1","Labels":labels}}

    def test_reproduce_only_the_paired_image_tag(self):
        with patch.object(source,"trusted",side_effect=lambda p,**kw:Path(p)):
            cfg=source.Inputs(self.current)
            args,env=cfg.arguments("manager",None)
            self.assertEqual(env["MANAGER_IMAGE_TAG"],"v1")
            self.assertEqual(args[args.index("--env-file")+1],str(self.env))
            self.assertNotIn("SITE",env)
            self.env.write_text("SITE=changed.test\n")
            with self.assertRaises(host.Stop):
                cfg.arguments("manager",None)
            self.current["manager"]["Config"]["Image"]="supabase-manager:v2"
            with self.assertRaises(host.Stop):
                source.Inputs(self.current)
            self.current["manager"]["Config"]["Labels"].pop(source.ENV_FILE)
            with self.assertRaises(host.Stop):
                source.origin(self.current)
        for path in ("../.env","/one,/two",str(self.env)):
            with self.assertRaises(host.Stop):
                source.external(path)

    def test_stale_manager_health_needs_new_success_for_each_service(self):
        req,containers=project()
        self.assertTrue(compose.check_workloads(req,containers,NOW))
        self.assertEqual(req["health"],"UNHEALTHY")
        for change in (dict(Pid=0),dict(Status="exited"),dict(Health={}),dict(OOMKilled=True),dict(Paused=True)):
            other=copy.deepcopy(containers)
            other["db"]["State"].update(change)
            with self.assertRaises(host.Stop):
                compose.check_workloads(req,other,NOW)
        for change in (dict(End=stamp(NOW-61)),dict(End=stamp(NOW+1)),dict(ExitCode=1)):
            other=copy.deepcopy(containers)
            other["db"]["State"]["Health"]["Log"][0].update(change)
            with self.assertRaises(host.Stop):
                compose.check_workloads(req,other,NOW)
        req["services"]["functions"]=True
        with self.assertRaises(host.Stop):
            compose.check_workloads(req,containers,NOW)
        req["services"]["functions"]=False
        req.update(status="STOPPED",health="STOPPED")
        with self.assertRaises(host.Stop):
            compose.check_workloads(req,containers,NOW)
        containers["db"]["State"].update(Status="exited",Pid=0,Running=False)
        self.assertTrue(compose.check_workloads(req,containers,NOW))
        containers["db"]["State"]["ExitCode"]=137
        with self.assertRaises(host.Stop):
            compose.check_workloads(req,containers,NOW)

    def test_mount_order_does_not_mask_actual_changes(self):
        req,items=project()
        mounts=items["db"]["Mounts"]=[dict(Source="/db",Destination="/data",RW=True),
                                       dict(Source="/config",Destination="/etc/config",RW=False)]
        original=compose.check_workloads(req,items,NOW)
        mounts.reverse()
        self.assertEqual(compose.check_workloads(req,items,NOW),original)
        for key,value in (("Source","/changed"),("RW",True),("Propagation","rshared"),("Destination","/etc/other")):
            changed=copy.deepcopy(items)
            changed["db"]["Mounts"][0][key]=value
            self.assertNotEqual(compose.check_workloads(req,changed,NOW),original)
        mounts.append(dict(mounts[0]))
        with self.assertRaises(host.Stop):
            compose.check_workloads(req,items,NOW)

    def test_recovery_scope_freshness_assets_and_ciphertext(self):
        repo=self.root/"repo"
        point=repo/"b1"
        point.mkdir(parents=True)
        key=self.root/"archive"
        key.write_bytes(b"ab"*32)
        (point/"database.tar.gz.enc").write_bytes(b"db")
        (point/"local.tar.gz.enc").write_bytes(b"files")
        b=dict(projectId="p1",systemId="456",backupId="b1",slug="shop",scope="local",
               createdAt=stamp(NOW-60),revision=3,templateSha256="t",imageId="i",
               sha256=host.sha(b"db"),bytes=2,assets=dict(sha256=host.sha(b"files"),bytes=5))
        manifest=point/"manifest.json"
        manifest.write_bytes(host.encode(dict(backup=b)))
        t=dict(projects={"shop":dict(id="p1",system="456")})
        entry=dict(repository=str(repo),keyFile=str(key),backupId="b1",manifestSHA256=host.file_sha(manifest))
        r=dict(targetSHA256=host.digest(t),points=dict(shop=entry))
        h=SimpleNamespace(cfg=dict(recovery=r),kind="compose",target=t,master=b"master",recovery=b"other",kit=self.root)
        live=dict(projects={"shop":dict(revision=3,image="i",template="t",assets="1"*64)})
        proof=dict(verified=True,drill=True,assetsExtracted=False,backup=b,
                   identity=dict(legacyRolesVerified=True,databaseJwtMatched=True))
        with patch.object(recovery,"trusted",side_effect=lambda p,**kw:Path(p)),patch.object(recovery,"command",return_value=host.encode(proof)) as verify:
            recovery.check(h,NOW,True,live)
            self.assertEqual(verify.call_args.kwargs["data"],b"1"*64)
            self.assertIn("--check-identity",verify.call_args.args[0])
            for bad in (dict(points={}),dict(targetSHA256="foreign"),dict(points=dict(shop=dict(entry,manifestSHA256="other")))):
                h.cfg["recovery"]=dict(r,**bad)
                with self.assertRaises(host.Stop):
                    recovery.check(h,NOW,True,live)
            h.cfg["recovery"]=r
            with self.assertRaises(host.Stop):
                recovery.check(h,NOW+86401,True,live)
            verify.return_value=host.encode(dict(proof,drill=False))
            with self.assertRaises(host.Stop):
                recovery.check(h,NOW,True,live)
            (point/"local.tar.gz.enc").write_bytes(b"other")
            with self.assertRaises(host.Stop):
                recovery.check(h,NOW,False)

    def test_survey_does_not_authorize_or_hide_an_unregistered_stopped_project(self):
        req,items=project()
        items["db"]["State"].update(Status="exited",Pid=0,Running=False)
        db=self.root/"manager.db"
        with sqlite3.connect(db) as con:
            con.executescript("""
            CREATE TABLE schema_migrations(version); INSERT INTO schema_migrations VALUES(64);
            CREATE TABLE admins(id); INSERT INTO admins VALUES(1);
            CREATE TABLE operations(status); CREATE TABLE project_configuration_leases(id);
            CREATE TABLE project_deployments(project_id,mode,node_id,generation);
            CREATE TABLE database_backups(project_id,scope);
            CREATE TABLE projects(id,slug,status,health,updated_at,services_json,config_revision,last_good_revision);
            INSERT INTO project_deployments VALUES('pid','standalone','local',1);
            """)
            con.execute("INSERT INTO projects VALUES ('pid','shop','STOPPED','STOPPED',?,?,3,3)",
                        (stamp(NOW),host.encode(req["services"])))
        con.close()
        (self.root/"shop").mkdir()
        (self.root/"shop"/"project.json").write_bytes(host.encode(dict(
                projectId="pid",slug="shop",revision=3,configuration=dict(revision=3))))
        with patch.object(compose,"Compose") as backend,patch.object(compose,"containers",return_value=items):
            svc=backend.return_value
            svc.db,svc.root=db,self.root
            svc.inputs.tag="v1"
            result=compose.audit_compose(self.root,{"project":"sbi"})
        self.assertFalse(result["authorized"])
        self.assertNotIn("approval",result)
        self.assertNotIn(b"pid",host.encode(result))
        self.assertEqual(result["projects"]["shop"]["blocked"],"no prior database identity registration")
        self.assertEqual(result["projects"]["shop"]["localPoints"],0)
        svc.stop.assert_not_called()

    @patch.object(compose,"docker")
    def test_preservation_seals_offline_assets_but_never_admits_a_database(self,docker):
        req,items=project()
        req.update(id="pid",revision=7,status="STOPPED",health="STOPPED",preservedCatalog="a"*64)
        root=self.root/"shop"
        for sub in ("volumes/db/data",".manager-runtime/generations/generation-3",".manager-template/files","volumes/functions"):
            (root/sub).mkdir(parents=True)
        (root/".manager-runtime/current").symlink_to("generations/generation-3")
        (root/"project.json").write_bytes(host.encode(dict(slug="shop",projectId="pid",revision=3)))
        db=items["db"]
        db["State"].update(Status="exited",Pid=0,Running=False)
        db["Config"]["Labels"]={source.LABEL+"project.working_dir":str(root),source.LABEL+"config-hash":"abc"}
        db["Mounts"]=[dict(Type="bind",Source=str(root/"volumes/db/data"),Destination="/var/lib/postgresql/data"),
                      dict(Type="volume",Name="supabase-manager-shop_db-config",Source="/vol",Destination="/etc/postgresql-custom"),
                      dict(Type="bind",Source=str(root/".manager-runtime/current"),Destination="/srv/runtime",RW=False)]
        volume=dict(Driver="local",Name="supabase-manager-shop_db-config",Mountpoint="/vol",Labels={source.LABEL+"project":"supabase-manager-shop"})
        docker.return_value=host.encode([volume])
        seal=preserve.seal(self.root,req,items)
        self.assertNotEqual(seal,preserve.seal(self.root,dict(req,preservedCatalog="b"*64),items))
        with self.assertRaises(host.Stop):
            preserve.seal(self.root,dict(req,proof="c"*64),items)
        saved='{"revision":7,"services":{"database":true,"storage":true}}'
        deployed='{"database":true,"storage":false}'
        marker,delta=preserve.catalog(deployed,saved,7)
        self.assertEqual(delta,["storage"])
        self.assertNotEqual(marker,preserve.catalog(deployed.replace("false","true"),saved,7)[0])
        with self.assertRaises(host.Stop):
            preserve.catalog(deployed,saved.replace("storage","functions"),7)
        reordered=copy.deepcopy(items)
        reordered["db"]["Mounts"].reverse()
        self.assertEqual(seal,preserve.seal(self.root,req,reordered))
        reordered["db"]["Mounts"][1]["Mode"]="ro"
        self.assertNotEqual(seal,preserve.seal(self.root,req,reordered))
        reordered["db"]["Mounts"].append(dict(reordered["db"]["Mounts"][0]))
        with self.assertRaises(host.Stop):
            preserve.seal(self.root,req,reordered)
        docker.return_value=host.encode([dict(volume,Options={"device":"other"})])
        with self.assertRaises(host.Stop):
            preserve.seal(self.root,req,items)
        docker.return_value=host.encode([volume])
        db["Mounts"][-1]["RW"]=True
        with self.assertRaises(host.Stop):
            preserve.seal(self.root,req,items)
        db["Mounts"][-1]["RW"]=False
        (root/".manager-template").rename(root/"legacy-cache")
        self.assertNotEqual(seal,preserve.seal(self.root,req,items))
        (root/"legacy-cache").rename(root/".manager-template")
        target=dict(projects={"live":dict(id="p2",system="891")},preserveStopped={"shop":dict(id="pid",revision=7,seal=seal)})
        self.assertEqual(preserve.policy(target),"shop:pid:7:"+seal)
        for bad in (dict(projects={}),dict(projects={"shop":{"id":"another"}}),dict(projects={"live":{"id":"pid"}})):
            with self.assertRaises(host.Stop):
                preserve.policy(dict(target,**bad))
        for change in (dict(status="RUNNING"),dict(id="p2"),dict(health="UNKNOWN")):
            with self.assertRaises(host.Stop):
                preserve.seal(self.root,dict(req,**change),items)
        for change in (dict(ExitCode=137),dict(Running=True),dict(Pid=1),dict(Error="bad")):
            changed=copy.deepcopy(items)
            changed["db"]["State"].update(change)
            with self.assertRaises(host.Stop):
                preserve.seal(self.root,req,changed)
        (root/"volumes/functions/f.ts").write_text("changed")
        self.assertNotEqual(seal,preserve.seal(self.root,req,items))
        svc=compose.Compose.__new__(compose.Compose)
        svc.host,svc.root=SimpleNamespace(target=target),self.root
        with patch.object(compose,"containers",return_value=items),patch.object(compose,"command") as call:
            for projects in ([req],[req,dict(req,slug="live")]):
                with self.assertRaises(host.Stop):
                    svc.runtime(dict(projects=projects))
            call.assert_not_called()
        db["Mounts"][0]["Source"]=str(self.root/"other")
        with self.assertRaises(host.Stop):
            preserve.seal(self.root,req,items)

    def test_r2_point_approval_is_not_a_switch_and_requires_existing_peer(self):
        cfg=dict(recovery=dict(captureR2="live"))
        service=SimpleNamespace(db=self.root/"manager.db",env={},check=lambda *args:None,
                                describe=lambda:dict(services=["manager","provisioner"]))
        service.db.write_bytes(b"fixture")
        def runtime(report,capture):
            capture["input"]=dict(request=dict(system="789"),binding=dict(container="db"))
            return {"test":"private"}
        service.runtime=runtime
        h=SimpleNamespace(kind="compose",target=dict(projects={"live":{"id":"pid"}}),cfg=cfg,
                          journal={},state=self.root/"new",binding="reviewed",inspect=lambda *args:{"core":"ok"})
        def trusted(p,**kw):
            return self.root
        with patch.object(recovery,"trusted",side_effect=trusted),patch.object(compose,"docker") as docker, \
                patch.object(recovery,"command") as command,patch.object(recovery.shutil,"disk_usage",
                    return_value=SimpleNamespace(free=1<<30)):
            catalog=b"|"+b"a"*64
            docker.return_value=b"789|100|3|20|0|0"+catalog
            wait=recovery.capture_r2(h,service,None)
            self.assertFalse(wait["authorized"])
            self.assertNotIn("approval",wait)
            docker.return_value=b"789|100|3|20|1|0"+catalog
            with self.assertRaises(host.Stop):
                recovery.capture_r2(h,service,None)
            docker.side_effect=[b"789|100|3|20|1|1"+catalog,str(self.root).encode()]
            plan=recovery.capture_r2(h,service,None)
            self.assertFalse(plan["serviceSwitch"])
            self.assertEqual(plan["action"],"capture-point")
            self.assertNotIn(b"private",host.encode(plan))
            # Equal count and sizes do not authorize different object versions.
            docker.side_effect=[b"789|100|3|20|1|1|"+b"b"*64]
            with self.assertRaises(host.Stop):
                recovery.capture_r2(h,service,plan["approval"])
            command.assert_not_called()

    def test_registered_joint_drill_is_bound_to_current_functions(self):
        import checkpoint
        point="b"*32
        op="c"*32
        bundle=self.root/(point+".enc")
        bundle.write_bytes(b"encrypted")
        report_file=self.root/"drills"/op/"report.json"
        report_file.parent.mkdir(parents=True)
        identity=dict(cluster="verified",operation="original")
        report=dict(identity=identity,status="VERIFIED",withinObjectives=True,point=point,
                    operation=op,sha256=host.file_sha(bundle),functionsSHA256="f"*64,
                    verifiedAt=stamp(NOW-2),target=stamp(NOW-250),objects=5)
        report_file.write_bytes(host.encode(report))
        target=dict(identity=identity,system="7741",repository=str(self.root))
        receipt=dict(receipt=str(report_file),targetSHA256=host.digest(target),verifiedAt=NOW-2,
                     sha256=host.file_sha(report_file),bundle=str(bundle))
        h=SimpleNamespace(kind="standard",cfg=dict(recovery=receipt),target=target)
        def snapshot(path):
            if path==self.root/"database-identity":
                return dict(identity=identity,system="7741",version=1)
            self.assertEqual(path,self.root/"joint-points"/point)
            return dict(report,phase="sealed")
        live=dict(functionsSHA256="f"*64,system="7741")
        with patch.object(recovery,"trusted",side_effect=lambda p,**kw:Path(p)),patch.object(checkpoint,"snapshot",side_effect=snapshot):
            self.assertTrue(recovery.check(h,NOW,True,live))
            with self.assertRaises(host.Stop):
                recovery.check(h,NOW,True,dict(live,functionsSHA256="e"*64))
            bundle.write_bytes(b"replaced")
            with self.assertRaises(host.Stop):
                recovery.check(h,NOW,False)
            report_file.write_bytes(b"verified")
            receipt["sha256"]=host.file_sha(report_file)
            with self.assertRaises((ValueError,host.Stop)):
                recovery.check(h,NOW,True,live)

    @unittest.skipUnless(os.geteuid()==0 and sys.platform=="linux","requires Linux root private files")
    def test_group_writable_original_is_never_executed(self):
        with tempfile.TemporaryDirectory(dir="/root") as temp:
            base=Path(temp)
            legacy=base/"original"
            legacy.mkdir()
            legacy.chmod(0o775)
            reviewed=base/"reviewed"
            reviewed.mkdir()
            private=base/".env"
            private.write_bytes(b"x")
            private.chmod(0o600)
            old=legacy/"docker-compose.yml"
            old.write_bytes(b"services: {}")
            old.chmod(0o664)
            mirror=reviewed/old.name
            mirror.write_bytes(old.read_bytes())
            source_data=dict(directory=str(legacy),envFile=str(private),files=[str(old)])
            with self.assertRaises(host.Stop):
                source.Inputs(self.current,source_data)
            cfg=source.Inputs(self.current,source_data,dict(file=str(mirror),sha256=host.file_sha(mirror)))
            args,_=cfg.arguments("example",None)
            self.assertIn(str(mirror),args)
            self.assertNotIn(str(old),args)
            old.write_bytes(b"foreign")
            with self.assertRaises(host.Stop):
                cfg.arguments("example",None)

    @unittest.skipUnless(os.environ.get("SBI_COMPOSE_FIXTURE_TAG"),"requires matching local Installer images")
    def test_real_compose_replay(self):
        tag=os.environ["SBI_COMPOSE_FIXTURE_TAG"]
        project="sbi-inputs-"+secrets.token_hex(5)
        self.file.write_text("""services:
  manager:
    image: supabase-manager:${MANAGER_IMAGE_TAG:-local}
    build: {context: .., dockerfile: deploy/Dockerfile.manager}
    environment:
      PUBLIC_ORIGIN: https://${SITE}
    network_mode: none
    depends_on: [provisioner]
  provisioner:
    image: supabase-provisioner:${MANAGER_IMAGE_TAG:-local}
    network_mode: none
    environment:
      PROVISIONER_IMAGE_REF: supabase-provisioner:${MANAGER_IMAGE_TAG:-local}
""")
        cmd=["docker","compose","-p",project,"--env-file",str(self.env),"-f",str(self.file)]
        def run(args,env):
            return subprocess.check_output(args,env=env,cwd=self.file.parent,timeout=45)
        env=dict(os.environ,MANAGER_IMAGE_TAG=tag)
        try:
            run(cmd+["create","--no-build","--pull","never"],env)
            live=compose.containers(project)
            self.assertEqual(source.origin(live)["envFile"],str(self.env))
            mirror=self.root/"reviewed"/self.file.name
            mirror.parent.mkdir()
            mirror.write_bytes(self.file.read_bytes())
            # On macOS the temporary tree is user owned. Linux ownership is
            # exercised separately by test_group_writable_original_is_never_executed.
            with patch.object(source,"trusted",side_effect=lambda p,**kw:Path(p)),patch.object(source,"legacy_bytes",return_value=[]):
                inputs=source.Inputs(live,replay=dict(file=str(mirror),sha256=host.file_sha(mirror)))
                args,settings=inputs.arguments(project,None)
                if sys.platform=="darwin":  # Docker Desktop installs the plugin in the user home.
                    settings["HOME"]=os.environ["HOME"]
                data=compose.docker(*args,"config","--hash=*",cwd=inputs.cwd,env=settings)
                self.assertEqual(dict(line.split() for line in data.decode().splitlines()),
                    {name:c["Config"]["Labels"][source.LABEL+"config-hash"] for name,c in live.items()})
        finally:
            run(cmd+["down","--volumes"],env)


if __name__=="__main__":
    unittest.main()

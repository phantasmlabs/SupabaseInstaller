import json
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import patch

import checkpoint
import v3_manager_backup as bridge
import v3_recovery


class BackupTest(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root=Path(tmp.name).resolve()
        self.state=root/'state'
        self.repo=root/'repo'
        self.repo.mkdir(mode=0o700)
        self.binding=dict(name='shop',namespace='prod',operation='1'*32,cluster='cluster')
        self.record=dict(name='shop',namespace='prod',operation='1'*32,keysUID='secret-id',installed=True,
                         identity=dict(cluster='cluster',namespaceUID='namespace-uid'))
        with checkpoint.locked(self.state) as j:
            j.write(self.record)
        self.read=bridge.Backups(self.binding,self.state,self.repo)
        self.history=dict(self.read.binding,action='history')
        self.backup=dict(self.history,action='backup')
        self.archive=dict(segments=1,baseSHA256='1'*64)

    def create(self,*args):
        item=dict(ref='set-'+'1'*16,identity=v3_recovery.bind(self.record),archive=self.archive,
                  start='2026-01-10T00:00:00Z',end='2026-01-10T00:00:01Z',meta=dict(path='/secret/db/path'))
        directory=self.repo/item['ref']
        directory.mkdir(mode=0o700)
        for f in ('base.tar.gz','archive.json'):
            (directory/f).touch()
        v3_recovery.save(directory,item)
        return item

    def test_drill_projection_is_private_and_bound(self):
        op="e"*32
        history=self.repo/"drills"
        history.mkdir(mode=0o700)
        (history/op).mkdir(mode=0o700)
        path=history/op/"report.json"
        report=dict(operation=op,identity=self.read.identity,status="VERIFIED",startedAt="2026-12-25T00:00:00Z",
                    verifiedAt="2026-12-25T00:00:20Z",rpoSeconds=1,rtoSeconds=20,withinObjectives=True,private="sensitive")
        path.write_text(json.dumps(report))
        path.chmod(0o600)
        view=bridge.latest_drill(self.repo,self.read.identity)
        self.assertEqual(view["rtoSeconds"],20)
        self.assertNotIn("sensitive",str(view))
        with self.assertRaises(ValueError):
            bridge.latest_drill(self.repo,{})

    def test_readonly(self):
        self.create()
        report=self.read.handle(self.history)
        self.assertTrue(report['backupDisabled'])
        self.assertFalse(report['jobs'][0]['verified'])
        self.assertNotIn('secret',json.dumps(report))
        for req in [self.backup,dict(self.history,cluster='wrong'),dict(self.history,action='restore'),
                    dict(self.history,repo='/tmp/other')]:
            with self.assertRaises(ValueError):
                self.read.handle(req)

    def test_read_only_login_aggregates(self):
        cmd = dict(self.history, action='loginReport')
        with self.assertRaises(ValueError):
            self.read.handle(cmd)
        svc = bridge.Backups(self.binding,self.state,self.repo,'/kubeconfig')
        for bad in (dict(cmd,sql='SELECT 1'),dict(cmd,namespace='other')):
            with self.assertRaises(ValueError):
                svc.handle(bad)
        row = dict(day_utc='2026-01-01',provider='custom:wechat',logins=2,
                   unique_users=1,recorded_links=0,recorded_unlinks=0)
        primary = dict(database=dict(failover=dict(primary='shop-pg')))
        with patch('release.kubectl'), patch('v3_recovery.source',return_value=primary), patch('core_pg.sql') as sql:
            sql.return_value = json.dumps([row])
            self.assertEqual(svc.handle(cmd),dict(loginReport=dict(days=[row])))
            self.assertEqual(sql.call_args.args[1],'shop-pg')
            self.assertIn('BEGIN READ ONLY',sql.call_args.args[-1])
            self.assertIn('auth.audit_log_entries',sql.call_args.args[-1])
            self.assertEqual(svc.jobs,[])
            for bad in (dict(row,email='private'),dict(row,provider='invalid'),dict(row,logins=-1)):
                sql.return_value = json.dumps([bad])
                with self.assertRaises(ValueError):
                    svc.handle(cmd)

    def test_write_then_reopen(self):
        write=bridge.Backups(self.binding,self.state,self.repo,'/kubeconfig')
        gate=threading.Event()
        def create(*args):
            gate.wait(3)
            return self.create()
        with patch('release.kubectl'),patch('v3_recovery.create',create),patch('v3_archive.verify',return_value=self.archive):
            receipt=write.handle(self.backup)
            self.assertEqual(write.handle(self.history)['jobs'][0]['status'],'RUNNING')
            with self.assertRaises(ValueError):
                write.handle(self.backup)
            gate.set()
            write.thread.join(4)
        reopened=bridge.Backups(self.binding,self.state,self.repo)
        report=reopened.handle(self.history)
        self.assertEqual(len(report['jobs']),1)
        job=report['jobs'][0]
        self.assertEqual(job['operationId'],receipt['operationId'])
        self.assertTrue(job['verified'])
        (self.repo/job['backupId']/'base.tar.gz').unlink()
        self.assertFalse(reopened.handle(self.history)['jobs'][0]['verified'])

    def test_failure(self):
        write=bridge.Backups(self.binding,self.state,self.repo,'/kubeconfig')
        with patch('release.kubectl'),patch('v3_recovery.create',side_effect=ValueError('secret')):
            write.handle(self.backup)
            write.thread.join(4)
        report=write.handle(self.history)
        self.assertNotIn('secret',json.dumps(report))
        self.assertEqual(report['jobs'][0]['status'],'FAILED')

    def test_joint_requires_explicit_host_policy_and_exact_request(self):
        svc=bridge.Backups(self.binding,self.state,self.repo,'/kube')
        point='a'*32
        for request in [dict(self.history,action="joint"),dict(self.history,action="jointRestore",point=point),
                        dict(self.history,action="joint",key="/tmp/key"),
                        dict(self.history,action="jointRestore",point="../other"),
                        dict(self.history,action="jointRestore",point=point,destination="other")]:
            with self.assertRaises(ValueError):
                svc.handle(request)
        self.assertEqual(svc.jobs,[])
        self.assertNotIn("jointEnabled",svc.handle(self.history))

    def test_joint_shares_admission_and_never_falls_back(self):
        from unittest.mock import Mock
        import v3_manager_joint
        svc=bridge.Backups(self.binding,self.state,self.repo,'/kube')
        gate=threading.Event()
        entered=threading.Event()
        def stop(*args,observation):
            entered.set()
            gate.wait(5)
            raise ValueError("secret path")
        svc.joint=Mock(spec=v3_manager_joint.Policy)
        svc.joint.target=None
        svc.joint.run.side_effect=stop
        request=dict(self.history,action="joint")
        with patch('release.kubectl'),patch('v3_recovery.create') as create:
            svc.handle(request)
            self.assertTrue(entered.wait(2), "joint worker did not reach the backup policy")
            report=svc.handle(self.history)
            self.assertTrue(report["jointEnabled"])
            self.assertFalse(report["jointRestoreEnabled"])
            self.assertEqual(report["jobs"][0]["scope"],"joint")
            for other in (self.backup,request,dict(self.history,action="jointRestore",point="b"*32)):
                with self.assertRaises(ValueError):
                    svc.handle(other)
            gate.set()
            svc.thread.join(4)
            create.assert_not_called()
        reopened=bridge.Backups(self.binding,self.state,self.repo)
        report=reopened.handle(self.history)
        self.assertNotIn('secret',json.dumps(report))
        self.assertEqual(report["jobs"][0]["status"],"FAILED")
        self.assertFalse(report["jobs"][0]["verified"])

    def test_joint_node_must_be_separate_and_pinned(self):
        from v3_manager_joint import Policy
        policy=Policy.__new__(Policy)
        layout=dict(db=dict(name="db"),replicas=[dict(name="replica")],witness=dict(name="witness"))
        for name,uid in (("db","u"),("replica","u"),("witness","u"),("new","wrong")):
            policy.target=dict(node=name,uid=uid)
            node=dict(name=name,uid="u",ready=True,schedulable=True,control=False)
            with patch("compute_nodes.discover",return_value=[node]),self.assertRaises(ValueError):
                policy.check_node(None,dict(identity=layout))

    def test_cut_requires_lock_and_release_proof(self):
        from v3_joint_cut import coordinated_time
        before={"catalog":{"system":"123"}}
        moment="2026-01-10T00:00:01Z"
        row=json.dumps([moment,before])
        with patch("core_pg.sql",return_value=row+"\nreleased") as sql:
            self.assertEqual(coordinated_time(None,"primary","query",before),moment)
            for bad in (row,"released",row+"\nother",json.dumps([moment,{}])+"\nreleased"):
                sql.return_value=bad
                with self.assertRaises(ValueError):
                    coordinated_time(None,"primary","query",before)

    def test_changed_import_stops_before_source_and_survives_reopen(self):
        import base64
        import hashlib
        import shutil
        import socketserver
        import sys
        import v3_manager_joint
        from project_worker import Project
        root=self.repo.parent
        def private(name,data):
            path=root/name
            path.write_bytes(data)
            path.chmod(0o600)
            return str(path)
        binary=root/"manager"
        shutil.copyfile(sys.executable,binary)
        binary.chmod(0o700)
        directory=root/"joint"
        directory.mkdir(mode=0o700)
        cfg=dict(manager=str(binary),directory=str(directory),database=private("db",b"db"),
                 binding=private("binding",b"{}"),tenant="shop",bucket="files",identity=self.read.identity,
                 restore=dict(node="other",uid="pinned",destination="sbi-restore-"+"a"*16))
        for i,name in enumerate(("key","control_key","master_key"),1):
            cfg[name]=private(name,base64.b64encode(bytes([i])*32))
        profile=Path(private("config",json.dumps(cfg).encode()))
        svc=bridge.Backups(self.binding,self.state,self.repo,"/lab",profile)
        digest=hashlib.sha256(b"original").hexdigest()
        point=digest[:32]
        seal=dict(phase="sealed",sha256=digest,ref="set-"+"a"*16,objects=2,target="2026-12-01T00:01:00Z")
        svc.joint.register(point,seal)
        bundle=svc.joint.bundle(point)
        bundle.write_bytes(b"original"+b"changed")
        bundle.chmod(0o600)
        with self.assertRaises(ValueError):
            svc.joint.register(point,seal)
        with patch("release.kubectl"),patch("v3_recovery.source") as source,patch("v3_joint.execute") as execute:
            reopened=bridge.Backups(self.binding,self.state,self.repo,"/lab",profile)
            path=str(root/"lab.sock")
            worker=Project(dict(reopened.binding,state=str(root/"worker"),uid="uid",kubeconfig="/lab",
                                backupSocket=path,v3View=True,readOnly=True))
            with socketserver.UnixStreamServer(path,bridge.Handler) as server:
                server.backups=reopened
                thread=threading.Thread(target=server.handle_request,daemon=True)
                thread.start()
                attempt=worker.handle(dict(reopened.binding,action="jointRestore",point=point))
                thread.join(5)
            reopened.thread.join(5)
            failed=reopened.jobs[0]
            self.assertEqual(failed["operationId"],attempt["operationId"])
            self.assertEqual(failed["status"],"FAILED")
            self.assertFalse(failed["verified"])
            self.assertIn("bundle authentication",failed["failure"])
            source.assert_not_called()
            execute.assert_not_called()
            self.assertEqual(list(directory.iterdir()),[bundle])

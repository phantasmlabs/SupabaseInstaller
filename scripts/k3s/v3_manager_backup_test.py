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

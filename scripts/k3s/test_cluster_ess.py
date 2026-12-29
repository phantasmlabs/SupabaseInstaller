import base64
from contextlib import nullcontext
import json
import os
from pathlib import Path
import tempfile
import unittest
from test_supabase_sql import use_sql_fixture
from unittest.mock import MagicMock, Mock, patch

import cluster_ess as cloud
import aliyun_single as single


class WorkerTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        use_sql_fixture(self, Path(tmp.name))
        self.root = Path(tmp.name).resolve()
        self.binding = dict(project='shop', cluster='uid', namespace='sbi-shop')
        self.client = Mock(cfg={})
        self.client.empty.return_value = 57
        self.client.submit.return_value = "asa-create"
        self.client.resolve.return_value = "i-new"
        self.client.node_name.return_value = "worker"
        self.client.inspect_worker.return_value = dict(status='Running', ip='10.0.1.25')
        self.client.worker_key.return_value = "ssh-ed25519 "+base64.b64encode(b'host').decode()
        self.client.detach.return_value = 'asa-detach'
        self.client.detached.return_value = True
        self.console = Mock(controller='i-master', region='cn-hangzhou', operation=None,
                            role='source', arn='role', digest='a'*64)
        self.console.identity.return_value = (None, '123456')
        self.project = Mock(credentials=self.root, console=self.console,
                            cfg=dict(account='123456',ecs=dict(instanceType='ecs.u1-c1m2.large',
                                     systemDiskGiB=100,zone='cn-hangzhou-h')))
        self.project.client.return_value = self.client
        self.key = '-----BEGIN OPENSSH PRIVATE KEY-----\n'+'sensitive'*20
        (self.root/'login').write_text(self.key)
        self.join = Mock(return_value=dict(ip='10.0.1.25', uid='worker-uid', name='worker'))
        self.connection = MagicMock()
        for p in [patch.dict(os.environ, SBI_ESS_JOIN_PROJECT='shop', SBI_ESS_JOIN_CLUSTER='uid'),
                  patch.object(single, 'launch_lock', return_value=nullcontext()),
                  patch.object(cloud.bundle, 'manifest'),patch.object(cloud.bundle,'transfer',return_value='test'),
                  patch.object(cloud.ssh,'connect',return_value=self.connection),
                  patch.object(cloud.ssh,'package')]:
            p.start()
            self.addCleanup(p.stop)

    def preview(self):
        return cloud.preview(self.project,self.root,self.binding)

    def apply(self, quote):
        return cloud.apply(self.project,self.root,self.binding,quote["approval"],self.join)

    def test_approval_once_and_replay(self):
        q = self.preview()
        self.assertEqual((q['hourlyCents'],q['diskGiB']),(57,100))
        self.client.submit.assert_not_called()
        self.assertEqual(self.apply(q),self.apply(q))
        self.client.submit.assert_called_once()
        self.client.detach.assert_called_once()
        self.client.fixed.assert_called_once()
        job,key = self.join.call_args.args
        self.assertEqual(key,self.key)
        self.assertEqual(job['id'],'i-new')
        self.assertIn('i-new',self.connection.__enter__.return_value.call_args.args[0])
        for path in self.root.rglob('*.json'):
            self.assertNotIn('sensitive',path.read_text())
        self.assertIsNone(self.console.operation)
        self.assertFalse(self.console.delegated)
        self.assertNotEqual(q["approval"],self.preview()["approval"])

    def test_refuse_unauthorized_project_or_cluster(self):
        for field in ('project','cluster'):
            with self.assertRaises(ValueError):
                cloud.preview(self.project,self.root,dict(self.binding,**{field:'foreign'}))
        self.console.identity.assert_not_called()
        self.client.submit.assert_not_called()

    def test_stale_and_expired_and_price_drift(self):
        old = self.preview()
        q = self.preview()
        with self.assertRaisesRegex(ValueError,'stale'):
            self.apply(old)
        with patch.object(cloud.time,'time',return_value=q['expires']), self.assertRaises(ValueError):
            self.apply(q)
        self.client.empty.return_value = 59
        with self.assertRaises(ValueError):
            self.apply(q)
        self.client.submit.assert_not_called()

    def test_lost_receipt_blocks_repurchase(self):
        q = self.preview()
        self.client.submit.side_effect = TimeoutError
        with self.assertRaises(TimeoutError):
            self.apply(q)
        with self.assertRaises(ValueError):
            self.apply(q)
        with self.assertRaises(ValueError):
            self.preview()
        self.client.submit.assert_called_once()
        self.assertIsNone(self.console.operation)
        self.assertFalse(self.console.delegated)

    def test_protect_controller(self):
        self.client.resolve.return_value = self.console.controller
        with self.assertRaisesRegex(ValueError,'protected'):
            self.apply(self.preview())
        self.client.detach.assert_not_called()
        self.join.assert_not_called()

    def test_failed_join_blocks_preview_and_keeps_receipt(self):
        self.join.side_effect = ValueError('failed')
        q = self.preview()
        with self.assertRaisesRegex(ValueError,'failed'):
            self.apply(q)
        self.assertEqual(json.loads((self.root/q['approval']/'base.json').read_text())['id'],'i-new')
        with self.assertRaises(ValueError):
            self.preview()
        self.client.submit.assert_called_once()


class LockTest(unittest.TestCase):
    def test_group_exclusion_and_permissions(self):
        with tempfile.TemporaryDirectory() as tmp:
            lock = Path(tmp).resolve()/'group.lock'
            lock.touch(mode=0o640)
            original = os.fstat
            def root_stat(fd):
                values = list(original(fd))
                values[4] = 0
                return os.stat_result(values)
            with patch.dict(os.environ,SBI_ESS_LOCK=str(lock)),patch.object(os,'fstat',side_effect=root_stat):
                with single.launch_lock(required=True):
                    with self.assertRaises(BlockingIOError),single.launch_lock():
                        self.fail()
                lock.chmod(0o666)
                with self.assertRaises(ValueError),single.launch_lock():
                    self.fail()


class ConfigTest(unittest.TestCase):
    def test_from_config_binds_existing_group_without_storage_or_shared_home(self):
        from types import SimpleNamespace
        import test_ecs
        import test_ess
        with tempfile.TemporaryDirectory() as tmp:
            state = Path(tmp).resolve()
            config = dict(ecs=test_ecs.CONFIG, ess=test_ess.GROUP, cluster=test_ecs.CLUSTER,
                          name='demo', controller='i-anchor', anchorIp='10.0.0.1', account='123456')
            cfg = state/'ess.json'
            cfg.write_text(json.dumps(config))
            args = SimpleNamespace(state=state,bundle=state/'bundle',digest='a'*64,server=config['anchorIp'])
            with patch.dict(os.environ, SBI_REGION='cn-hangzhou', SBI_RAM_ROLE='source',
                            SBI_DEPLOY_ROLE_ARN='acs:ram::123456:role/Installer',
                            SBI_ROS_PROJECT='demo', SBI_ROS_TARGET='new', SBI_CONTROLLER_ID='i-anchor',
                            SBI_SINGLE_ESS=str(cfg), SBI_ESS_LOCK=str(state/'lock'),
                            CREDENTIALS_DIRECTORY=str(state)):
                project = cloud.from_config(args)
                self.assertEqual(project.client().group, config['ess']['groupId'])
                self.assertEqual(Path(os.environ['HOME']),state/'ess-identity/identity')
                args.server = '10.0.0.2'
                with self.assertRaisesRegex(ValueError,'anchor'):
                    cloud.from_config(args)

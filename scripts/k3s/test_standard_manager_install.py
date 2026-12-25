from contextlib import ExitStack
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch
import json
import tempfile
import unittest

import standard_manager_install as manager


class EmbeddedManager(unittest.TestCase):
    def setUp(self):
        cleanup = ExitStack()
        self.addCleanup(cleanup.close)
        temp = Path(cleanup.enter_context(tempfile.TemporaryDirectory()))
        for name, val in [('ROOT',temp/'private'),('STATE',temp/'state'),('SYSTEM',temp/'unit')]:
            cleanup.enter_context(patch.object(manager, name, val))
        cleanup.enter_context(patch.object(manager.standard_gateway,'upstreams',
                              return_value=dict(auth='10.0.1.3:9999', storage='10.0.1.4:5000')))
        cleanup.enter_context(patch.object(manager.standard_gateway,'legacy_keys',return_value=('anon','private')))
        self.record = dict(name='shop',namespace='sbi-shop',operation='a'*32,
                           identity=dict(origin='https://shop.example.test',cluster='cluster'),installed=True)
        self.args = SimpleNamespace(manager_binary=manager.BINARY, manager_port=18080,
                                    project_origin='https://shop.example.test', entry_config=None)

    def prepare(self):
        return manager.prepare(None, self.record,manager.ROOT,manager.STATE,manager.CONTROL)

    def test_binding_is_immutable(self):
        env=self.prepare()
        self.assertEqual(self.prepare(),env)
        self.assertEqual(env['MANAGER_LISTEN_ADDR'],'127.0.0.1:18080')
        self.assertEqual(env['PROJECT_SERVERS_SOCKET'],manager.CONTROL)
        binding=json.loads(Path(env['CLUSTER_PROJECT_BINDING_FILE']).read_bytes())
        self.assertEqual(binding['authIP'],'10.0.1.3')
        self.assertEqual(binding['operation'],'a'*32)
        self.assertEqual(Path(binding['tokenFile']).stat().st_mode & 0o777,0o600)
        self.record['operation']='b'*32
        with self.assertRaises(ValueError):
            self.prepare()

    def test_failed_start_does_not_erase_keys_or_database(self):
        manager.STATE.mkdir()
        def fail(_):
            (manager.STATE/'manager.db').write_bytes(b'preserve')
            raise ValueError('failed')
        with patch.object(manager,'preflight'), patch.object(manager,'system') as system, patch.object(
                manager,'healthy',fail), self.assertRaisesRegex(ValueError,'failed'):
            manager.install(self.args,self.record,None)
        self.assertFalse(manager.SYSTEM.exists())
        self.assertIn(b'SBI_REQUIRE_ADMIN_MFA=1\n',(manager.ROOT/'manager.env').read_bytes())
        self.assertEqual((manager.STATE/'manager.db').read_bytes(),b'preserve')
        system.assert_any_call('stop',manager.UNIT)
        expected=(manager.ROOT/'master').read_bytes()
        with patch.object(manager,'preflight'), patch.object(manager,'system'), patch.object(
                manager,'healthy',return_value=True):
            result=manager.install(self.args,self.record,None)
        self.assertEqual((manager.ROOT/'master').read_bytes(),expected)
        self.assertEqual(result['origin'],'http://127.0.0.1:18080')

    def test_original_single_path_is_untouched(self):
        self.assertIsNone(manager.install(SimpleNamespace(),self.record,None))
        self.assertFalse(manager.ROOT.exists())

    def test_existing_active_service_not_stopped(self):
        manager.SYSTEM.write_bytes(manager.TEMPLATE.read_bytes())
        with patch.object(manager,'preflight'), patch.object(manager,'system',return_value=True) as system, patch.object(
                manager,'healthy',side_effect=ValueError('unhealthy')), self.assertRaises(ValueError):
            manager.install(self.args,self.record,None)
        self.assertTrue(manager.SYSTEM.exists())
        self.assertNotIn('stop',[c.args[0] for c in system.call_args_list])

import contextlib
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import standard_binding as binding
import standard_deploy as deploy


class Deployment(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.folder = Path(tmp.name)
        self.record = dict(installed=True, identity=dict(cluster='abc'), name='shop', namespace='lab',
                           operation='a'*32)
        self.key = self.folder/'ssh'
        self.key.write_text('private-material' * 20)
        self.key.chmod(0o600)
        self.source = self.folder/'hosts'
        self.source.write_text(json.dumps([dict(role='witness', user='root', host='10.10.2.3',
            port=22, fingerprint='SHA256:example', keyFile=str(self.key))]))
        self.source.chmod(0o600)

    def test_reading_a_key_requires_a_private_regular_file(self):
        self.key.chmod(0o644)
        with self.assertRaises(ValueError):
            deploy.targets(self.source)
        self.key.unlink()
        self.key.symlink_to(self.source)
        with self.assertRaises(OSError):
            deploy.targets(self.source)

    def test_plan_apply_and_network_confirmation(self):
        actions = []
        hosts = deploy.targets(self.source)
        plan = [{k:v for k,v in hosts[0].items() if k != 'privateKey'}]
        def call(identity, req):
            self.assertEqual(identity['id'], 'ha.k3s-'+'a'*32)
            actions.append(req['action'])
            if req['action']=='status':
                return dict(phase='idle')
            if req['action']=='haPlan':
                return dict(phase='planned', progress='Additional network access',
                            haPlan=dict(targets=plan,approval='one-time'))
            self.assertEqual(req['approval'],'one-time')
            return dict(phase='joined',haStage='complete')
        with patch.object(deploy, 'rpc', call), contextlib.redirect_stdout(io.StringIO()) as output:
            deploy.deploy(self.record, hosts, False)
            with self.assertRaises(SystemExit):
                deploy.deploy(self.record, hosts, True)
            deploy.deploy(self.record, hosts, True, True)
        self.assertNotIn('private-material',output.getvalue())
        self.assertEqual(actions,['status','haPlan']*3+['haApply'])

    def test_wrong_project_or_peer_is_not_success(self):
        current = dict(starter=dict(phase='protected',standby='b',witness='c'),nodes=[])
        with patch.object(deploy, 'rpc', return_value=current):
            with self.assertRaises(ValueError):
                deploy.deploy(self.record, deploy.targets(self.source), True)

    def test_binding_is_project_scoped_and_does_not_overwrite(self):
        source = self.folder/'binding'
        config = dict(api='https://shop.test',tlsDirectory=str(self.folder))
        source.write_text(json.dumps(config))
        with patch.object(binding, 'ENTRIES', self.folder/'entries'), patch.object(
                binding.gateway,'TLS_ROOT',self.folder/'tls'), patch.object(
                binding.gateway,'read_certificate',return_value=(b'cert',b'private')), patch.object(
                binding.gateway,'verify_tls'):
            binding.install(source,self.record)
            binding.install(source,self.record)
            op = self.record['operation']
            info = json.loads(binding.path(op).read_bytes())
            self.assertNotIn('tlsDirectory',info)
            self.assertEqual(info['operation'],op)
            self.assertEqual((binding.gateway.TLS_ROOT/op/'privkey.pem').stat().st_mode & 0o777,0o600)
            source.write_text(json.dumps(dict(config,api='https://another.test')))
            with self.assertRaises(ValueError):
                binding.install(source,self.record)

    def test_reject_unsafe_or_ambiguous_entry(self):
        for bad in (dict(api='https://user@host'),dict(api='http://host'),dict(api='https://host/path'),
                    dict(entryVIP='1.1.1.1'),dict(entryHaVip='127.0.0.1'),dict(key='inline'),
                    dict(entryVIP='10.1.1.2',entryHaVip='10.1.1.3')):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                binding.validate(dict({'api':'https://shop.test'},**bad))

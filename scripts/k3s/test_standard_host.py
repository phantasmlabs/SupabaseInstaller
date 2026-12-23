from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest import TestCase
from unittest.mock import patch, Mock

import standard_host as host
import standard_install as install


class Preflight(TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name).resolve()
        self.system = self.base / "system"
        self.system.mkdir()
        self.config = self.base / "config"
        self.config.mkdir()

    def test_read_only_check(self):
        args = SimpleNamespace(project='shop',namespace='lab',check=True,manager_binary='/opt/sbi/bin/manager')
        manager = Mock()
        with patch.object(install,'STATE',self.base), patch.object(install,'CONFIG',self.config), \
                patch.object(install,'preflight'), patch.object(install.bundle,'verify',return_value='v1'), \
                patch.object(host,'inspect',return_value=dict(node='a')), \
                patch.object(install,'private_directory',side_effect=AssertionError), \
                redirect_stdout(StringIO()) as output:
            install.execute(args,manager)
        self.assertEqual(json.loads(output.getvalue())['check'],'passed')
        manager.preflight.assert_called_once_with(args)
        manager.install.assert_not_called()
        self.assertFalse((self.base/'shop').exists())

    def test_private_subnet(self):
        items = [dict(scope='global',local=ip,prefixlen=24)
                 for ip in ('10.0.0.1','192.168.2.4','203.0.113.16','127.0.0.1','169.254.1.2')]
        self.assertEqual(host.private_interfaces([dict(flags=['UP'],addr_info=items),
                        dict(flags=['DOWN'],addr_info=items)]),['10.0.0.1','192.168.2.4'])

    def test_rollback_restores_only_managed_config(self):
        previous = self.config/'join.env'
        previous.write_text('before')
        previous.chmod(0o600)
        data = self.base/'checkpoint.json'
        data.write_text('committed')
        created = self.system/'sbi-project-guard.socket'
        with patch.object(host,'unit_state',side_effect=[(False,False),(True,True),(True,True),(True,True)]), \
                patch.object(host.subprocess,'run') as action, self.assertRaisesRegex(ValueError,'RPC failed'):
            with host.enrollment(self.config,self.system):
                previous.write_text('after')
                created.write_text('new')
                raise ValueError('RPC failed')
        self.assertEqual(previous.read_text(),'before')
        self.assertEqual(previous.stat().st_mode & 0o777,0o600)
        self.assertFalse(created.exists())
        self.assertEqual(data.read_text(),'committed')
        self.assertEqual([c.args[0] for c in action.call_args_list],[
            ['systemctl','stop',created.name],['systemctl','disable',created.name],['systemctl','daemon-reload']])

    def test_distinguish_missing_unit_from_inaccessible_systemd(self):
        with patch.object(host.subprocess,'run') as run:
            run.return_value = host.subprocess.CompletedProcess([],4,'LoadState=not-found\n')
            self.assertEqual(host.unit_state('service'),(False,False))
            run.return_value = host.subprocess.CompletedProcess([],1,'')
            with self.assertRaises(host.subprocess.CalledProcessError):
                host.unit_state('service')

    def test_conflicting_symlink_prevents_mutation(self):
        (self.config/'join.env').symlink_to(self.system/'other')
        with self.assertRaises(ValueError),host.enrollment(self.config,self.system):
            self.fail('mutation started')

    def test_rollback_reports_restore_errors(self):
        with patch.object(host,'unit_state',return_value=(False,False)), \
                patch.object(host.subprocess,'run',side_effect=OSError()), \
                self.assertRaisesRegex(RuntimeError,'incomplete enrollment rollback'):
            with host.enrollment(self.config,self.system):
                raise ValueError('error')

"""Exercise bootstrap profile changes against a private fake filesystem only."""
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import elastic_pg


class MappingTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        source = Path(__file__).with_name('bootstrap.sh').read_text().split("<<'SBI_RUNC'\n")[1].split('\nmap_runtime(Path')[0]
        # Restrict the fixture to the temp directory even when the test runs as root.
        scope = {}
        exec(source.replace('/var/lib/rancher/k3s/data/', str(self.root)+'/')
             .replace('target, *target.parents, profile, *profile.parents','target, profile')
             .replace('path.stat().st_uid or','path.stat().st_uid != os.getuid() or'), scope)
        self.binary = self.root/('a'*64)/'bin/runc'
        self.binary.parent.mkdir(parents=True)
        self.binary.touch(mode=0o755)
        self.profile = self.root/'runc'
        self.original = 'profile runc /usr/{bin,sbin}/runc flags=(unconfined) {\n  userns,\n}\n'
        self.profile.write_text(self.original)
        profiles = self.root/'profiles'
        profiles.write_text('runc (unconfined)\n')
        self.apply = lambda: scope['map_runtime'](self.root, self.binary, self.profile, profiles)

    def test_exact_binary_and_replay(self):
        with patch.object(subprocess, 'run') as parser:
            self.apply()
            self.apply()
            self.assertEqual([c.args[0][1] for c in parser.call_args_list], ['-Q','-r','-r'])
        self.assertEqual(self.profile.read_text(), self.original.replace('/usr/{bin,sbin}/runc',
                         '/{usr/bin/runc,usr/sbin/runc,'+str(self.binary)[1:]+'}'))

    def test_failed_reload_restores_original(self):
        with patch.object(subprocess, 'run', side_effect=[None,RuntimeError(),None]), self.assertRaises(RuntimeError):
            self.apply()
        self.assertEqual(self.profile.read_text(), self.original)

    def test_unknown_policy_untouched(self):
        self.profile.write_text('custom')
        with patch.object(subprocess, 'run') as parser, self.assertRaises(ValueError):
            self.apply()
        parser.assert_not_called()
        self.assertEqual(self.profile.read_text(), 'custom')

    def test_first_boot_signal(self):
        probe = elastic_pg.SUPABASE_BOOT.split('test ! -e staging')[1].split('  initdb')[0]
        for prefix, code in [('',0), ('kill() { return 1; }\nsleep() { :; }\n',74)]:
            result = subprocess.run(['sh','-ec',prefix+probe],capture_output=True)
            self.assertEqual(result.returncode, code, result.stderr)

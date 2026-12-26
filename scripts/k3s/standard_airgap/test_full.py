import hashlib
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest

sys.path.insert(0,str(Path(__file__).resolve().parent))
import full


class Distribution(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.src = self.root/'input'
        self.src.write_bytes(b'payload')

    def test_archive_contains_exactly_the_manifest_and_checksums(self):
        selected = {'bin/manager': self.src, 'bin/provisioner': self.src, 'metrics-adapter/adapter': self.src,
                    'metrics-adapter/Dockerfile': self.src, 'offline-amd64/install.sh': self.src,
                    'scripts/install.sh': self.src, 'digest': self.src}
        target = self.root/'archive.tar'
        full.write_archive(target,selected)
        with tarfile.open(target) as archive:
            self.assertEqual({f.name for f in archive if f.isfile()},set(selected)|{'SHA256SUMS'})
            checksums = archive.extractfile('SHA256SUMS').read().decode().splitlines()
            for line in checksums:
                digest, name = line.split('  ')
                member = archive.getmember(name)
                self.assertEqual(digest,hashlib.sha256(archive.extractfile(member).read()).hexdigest())
                self.assertEqual(member.uid,0)
                self.assertEqual(member.mode,0o755 if name.startswith(('bin/', 'scripts/')) or name=='metrics-adapter/adapter' else 0o644)
            self.assertEqual(len(checksums),len(selected))

    def test_refuse_symlink_and_overwrite(self):
        link = self.root/'link'
        link.symlink_to(self.src)
        with self.assertRaises(ValueError):
            full.write_archive(self.root/'archive.tar', {'payload':link})
        with self.assertRaises(FileExistsError):
            full.write_archive(self.src, {})
        self.assertEqual(self.src.read_bytes(),b'payload')
        with self.assertRaisesRegex(ValueError,'changed during packaging'):
            full.write_archive(self.root/'bad.tar', {'payload':self.src}, {'payload':'invalid'})

    def test_release_entrypoints(self):
        for src in ('install.sh', 'rebuild.sh'):
            subprocess.run(['bash','-n',str(full.HERE/src)],check=True)
        required = {'standard_manager_install.py','standard_host.py','sbi-standard-manager.service',
                    'standard_install.py','project_ha.py','project_servers.py','standard_config.py'}
        self.assertTrue(required <= {src.name for src in full.installer.sources()})

import hashlib
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).resolve().parent))
import full


class Distribution(unittest.TestCase):
    def test_v3_ships_shared_fields_without_lab_or_native_tools(self):
        installer = full.installer
        sql = installer.aliyun_boot.supabase_sql
        import standard_envoy
        with patch.object(sql, "read"), patch.object(standard_envoy, "official"):
            files = installer.release_files()
        self.assertEqual(files["scripts/k3s/v3_fields.py"], installer.ROOT / "deploy/local-workers/settings.py")
        for key in ("v3", "v3_manager_settings", "v3_reads", "v3_recovery", "project_starter"):
            self.assertIn(f"scripts/k3s/{key}.py", files)
        self.assertIn("scripts/migrate-ha-postgres.py", files)
        self.assertNotIn("scripts/k3s/migration.py", files)
        for path in files:
            self.assertFalse(path.startswith(("deploy/local-workers/", "experiments/", "scripts/ha-lab/",
                                              "apps/haedge/", "deploy/systemd/supabase-ha-backup@",
                                              ".v3-acceptance/")), path)
            self.assertNotIn(Path(path).name, {"build-ha-primary.py", "install-ha-backup.py",
                                              "upgrade-ha-app-services.py"})
            self.assertNotIn("ha-region", path)
            self.assertNotIn("ha-read-cache", path)

    def test_packaged_dispatch_lists_only_installed_tools(self):
        sql = full.installer.aliyun_boot.supabase_sql
        import standard_envoy
        with patch.object(sql, "read"), patch.object(standard_envoy, "official"):
            files = full.installer.release_files()
        entry = "scripts/install-supabase-node.sh"
        for name in files:
            target = self.root/name
            target.parent.mkdir(parents=True, exist_ok=True)
            if name == entry:
                target.write_bytes(files[name].read_bytes())
            else:
                target.touch()
        def run(*args):
            return subprocess.run(["bash", entry, *args], cwd=self.root, capture_output=True, text=True)
        help_text=run("k3s","--help").stdout.split()[1].split("|")
        self.assertIn("v3", help_text)
        for command in ("migrate","evolve","cores","database","dashboard","core-shrink","social-resize","social-gateway"):
            self.assertNotIn(command, help_text)
            result=run("k3s",command,"--help")
            self.assertEqual(result.returncode, 1)
            self.assertIn("unavailable", result.stderr)
        self.assertNotIn("workloads",run("--help-native-ha").stdout)
        self.assertEqual(run("workloads","--help").returncode, 1)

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
                    'standard_install.py','project_ha.py','project_servers.py','standard_config.py',
                    'public_entry.py','mixed_topology.py','realtime_member.py','realtime_election.py'}
        self.assertTrue(required <= {src.name for src in full.installer.sources()})

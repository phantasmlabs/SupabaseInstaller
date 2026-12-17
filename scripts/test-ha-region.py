#!/usr/bin/python3 -I
"""Offline package boundary and orchestration tests. Never contacts Docker."""
import base64
import importlib.util
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("region", Path(__file__).with_name("ha-region.py"))
region = importlib.util.module_from_spec(spec)
spec.loader.exec_module(region)
IMAGE = "sha256:" + "a" * 64
EXTRA = "sha256:" + "b" * 64
POINT = dict(backupId="snapshot1", scope="local", format="postgres17-base-v1", projectId="project1", slug="app",
             revision=17, imageId=IMAGE)
REAL_RUN = region.run


class RegionalRecovery(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        old = os.umask(0o077)
        self.addCleanup(os.umask, old)
        self.root = d = Path(temp.name).resolve()
        self.args = SimpleNamespace(repository=d / "source", id="snapshot1", provisioner=d / "provisioner",
                                    manager=None, manager_bundle=None, target=d / "kit", bundle=d / "kit",
                                    key_file=d / "backup.key", image_id=[EXTRA], command="restore")
        self.args.key_file.write_bytes(b"ac"*32 + b"\n")
        self.args.repository.mkdir()
        self.args.provisioner.write_bytes(b"trusted provisioner")
        self.args.provisioner.chmod(0o700)
        self.calls = []
        self.loaded = False
        fake = patch.object(region, "run", side_effect=self.run_local)
        fake.start()
        self.addCleanup(fake.stop)

    def run_local(self, argv, env=region.ENV, stdin=None):
        self.calls.append(argv)
        self.assertFalse(set(env) & {"MASTER_ENCRYPTION_KEY", "MANAGER_TOKEN", "PROJECT_ROOT", "PROVISIONER_TOKEN"})
        if argv[0] == "docker":
            self.assertEqual(argv[1], "image")
            if argv[2] == "save":
                self.assertEqual(argv[4:], [str(self.args.bundle / "images.tar"), IMAGE, EXTRA])
                Path(argv[4]).write_bytes(b"offline image archive")
            elif argv[2] == "load":
                self.assertEqual(Path(argv[4]).read_bytes(), b"offline image archive")
                self.loaded = True
            else:
                self.assertEqual(argv[2], "inspect")
                return argv[-1].encode()
            return b""
        if argv[1] == "restore-project-assets":
            self.assertEqual(stdin, self.args.assets_key_file.read_bytes().strip() + b"\n")
            self.assertEqual(argv[2:4], ["project1", "snapshot1"])
            self.assertEqual(Path(argv[4]).read_bytes(), b"sealed" * 10)
            dest = Path(argv[-1])
            dest.mkdir()
            for name in ("cert.pem", "key.pem", "ingress.conf", "project-secrets.json"):
                (dest / name).write_bytes(b"private")
            (dest / "backup.json").write_text(json.dumps(POINT))
            return b""
        if argv[1] == "restore-control-plane":
            self.assertEqual(stdin, self.args.control_key_file.read_bytes())
            return REAL_RUN(argv, env, stdin)
        self.assertEqual(Path(argv[0]).read_bytes(), b"trusted provisioner")
        self.assertEqual(argv[2:5], ["--id", "snapshot1", "--target"])
        dest = Path(argv[-1])
        if argv[1] == "export-backup":
            folder = dest / "snapshot1"
            folder.mkdir(parents=True)
            for name in region.FILES:
                (folder / name).write_bytes(name.encode())
            return json.dumps({"backup": POINT, "segments": 0})
        self.assertEqual(argv[1], "restore-point")
        self.assertTrue(self.loaded)
        self.assertNotEqual(Path(argv[0]).parent, self.args.bundle)
        self.assertEqual(Path(env["DATABASE_BACKUP_ROOT"]), Path(argv[0]).parent / "archives")
        self.assertEqual(self.args.target, dest)
        dest.mkdir()
        return json.dumps(dict(state="stopped", backup=POINT, target=str(dest), format="isolated-postgres17-v1",
                               identity=dict(legacyRolesVerified=True, databaseJwtMatched=True,
                                             asymmetricBundle="verified")))

    def pack(self):
        receipt = region.pack(self.args)
        self.args.manifest_sha256 = receipt["manifestSha256"]
        self.args.target = self.root / "restored"
        self.calls.clear()
        self.args.provisioner.unlink()
        shutil.rmtree(self.args.repository)

    def test_no_source_restore_and_no_overwrite(self):
        self.pack()
        self.assertFalse((self.args.bundle / self.args.key_file.name).exists())
        self.assertEqual(region.verified(self.args)["backup"], POINT)
        self.assertEqual(self.calls, [])
        status = region.restore(self.args)
        self.assertEqual(status["state"], "stopped")
        self.assertEqual([a[2] for a in self.calls[:-1]], ["load", "inspect", "inspect"])
        with self.assertRaises(ValueError):
            region.restore(self.args)
        self.assertEqual(len(self.calls), 4)

    def test_no_execution_on_bad_signature_pin_payload_or_extra_file(self):
        self.pack()
        a = self.args
        pin = a.manifest_sha256
        a.manifest_sha256 = "0"*64
        with self.assertRaises(ValueError):
            region.restore(a)
        a.manifest_sha256 = pin
        for p in (a.key_file, a.bundle / "region.mac", a.bundle / "images.tar", a.bundle / "provisioner",
                  a.bundle / "archives/snapshot1/local.tar.gz.enc"):
            original = p.read_bytes()
            p.write_bytes(b"ad"*32 if p == a.key_file else original[:-1]+bytes([original[-1] ^ 1]))
            with self.assertRaises(ValueError):
                region.restore(a)
            p.write_bytes(original)
        (a.bundle / "secret").touch()
        with self.assertRaises(ValueError):
            region.restore(a)
        (a.bundle / "secret").unlink()
        binary = a.bundle / "provisioner"
        binary.rename(self.root / "binary")
        binary.symlink_to(self.root / "binary")
        with self.assertRaises(ValueError):
            region.restore(a)
        self.assertEqual(self.calls, [])
        self.assertFalse(a.target.exists())

    def test_invalid_manager_archive_and_wrong_kind(self):
        self.args.manager = self.args.provisioner
        self.args.manager_bundle = self.root / "db"
        self.args.manager_bundle.write_bytes(b"SQLite format 3")
        with self.assertRaises(ValueError):
            region.pack(self.args)
        self.assertFalse(self.calls)
        self.args.manager = self.args.manager_bundle = None
        with patch.dict(POINT, {"scope": ""}), self.assertRaises(ValueError):
            region.pack(self.args)
        self.assertFalse(self.args.target.exists())

    def test_image_drift_aborts_before_restore(self):
        self.pack()
        with patch.object(region, "run", return_value=b"wrong image") as run, self.assertRaises(ValueError):
            region.restore(self.args)
        self.assertEqual(run.call_count, 2)
        self.assertFalse(self.args.target.exists())

    @unittest.skipUnless(os.getenv("REGION_MANAGER_BIN"), "set REGION_MANAGER_BIN to a trusted local Manager build")
    def test_real_manager_without_source(self):
        a = self.args
        a.manager = self.root / "manager"
        shutil.copyfile(os.environ["REGION_MANAGER_BIN"], a.manager)
        a.manager.chmod(0o700)
        a.manager_bundle = self.root / "manager.enc"
        db = self.root / "manager.db"
        c = sqlite3.connect(db)
        c.executescript("""CREATE TABLE schema_migrations(version INTEGER); INSERT INTO schema_migrations VALUES (54);
            CREATE TABLE projects(id TEXT, slug TEXT, config_revision INTEGER);
            INSERT INTO projects VALUES ('project1','app',17);
            CREATE TABLE ha_servers(state TEXT);
            CREATE TABLE database_backups(operation_id TEXT, project_id TEXT, slug TEXT, revision INTEGER,
                scope TEXT, manifest_json TEXT);
            CREATE TABLE managed_nodes(state TEXT, invitation_digest BLOB, expires_at_ns INTEGER);
            CREATE TABLE operations(id TEXT, type TEXT, status TEXT);
            INSERT INTO operations VALUES ('snapshot1','BACKUP','SUCCEEDED');
            CREATE TABLE sessions(id TEXT); INSERT INTO sessions VALUES ('session');""")
        c.execute("INSERT INTO database_backups VALUES ('snapshot1','project1','app',17,'local',?)", (json.dumps(POINT),))
        c.commit()
        c.close()
        a.control_key_file = self.root / "control.key"
        a.control_key_file.write_bytes(base64.b64encode(b"x"*32)+b"\n")
        subprocess.run([str(a.manager), "backup-control-plane", str(a.manager_bundle)],
                       env=dict(region.ENV, MANAGER_DATABASE_PATH=str(db)), input=a.control_key_file.read_bytes(), check=True)
        a.project_assets = self.root / "assets.enc"
        a.project_assets.write_bytes(b"sealed" * 10)
        self.pack()
        a.project_assets.unlink()
        for source in (a.manager, a.manager_bundle, db):
            source.unlink()
        a.command = "restore-manager"
        receipt = region.restore(a)
        self.assertEqual(receipt["inventory"]["projects"], 1)
        self.assertEqual(len(self.calls), 1)
        c = sqlite3.connect(a.target / "manager.db")
        self.assertEqual(c.execute("SELECT count(*) FROM sessions").fetchone(), (0,))
        self.assertEqual(c.execute("SELECT isolated FROM region_recovery_isolation").fetchone(), (1,))
        c.execute("CREATE TABLE project_deployments(project_id TEXT, node_id TEXT, mode TEXT, generation INTEGER)")
        c.execute("INSERT INTO project_deployments VALUES ('project1','node-a','standalone',1)")
        c.commit()
        c.close()
        name = region.hashlib.sha256(b"supabase-manager/v1\0node-a\0project1\0app").hexdigest()[:32]
        region.match_manager(a.target / "manager.db", dict(POINT, slug="remote-" + name))
        with self.assertRaises(ValueError):
            region.match_manager(a.target / "manager.db", dict(POINT, slug="remote-" + "0"*32))
        with self.assertRaises(ValueError):
            region.match_manager(a.target / "manager.db", dict(POINT, revision=18))
        a.command = "restore-all"
        a.target = self.root / "combined-project"
        a.control_target = self.root / "combined-control"
        self.calls.clear()
        with self.assertRaises(ValueError):
            region.restore(a)
        a.assets_key_file = a.control_key_file
        with self.assertRaises(ValueError):
            region.restore(a)
        self.assertFalse(a.control_target.exists())
        self.assertFalse(self.calls)
        a.assets_key_file = self.root / "asset.key"
        a.assets_key_file.write_bytes(base64.b64encode(b"z" * 32))
        receipt = region.restore(a)
        self.assertTrue((a.control_target / "project-assets/key.pem").is_file())
        self.assertEqual(receipt["state"], "isolated")
        self.assertEqual(receipt["recovery"]["state"], "stopped")
        self.assertTrue((a.control_target / "inventory.json").is_file())
        self.assertEqual(self.calls[1][1], "restore-control-plane")
        self.assertEqual(self.calls[-1][1], "restore-point")
        self.calls.clear()
        a.target = self.root / "different-target"
        with self.assertRaises(ValueError):
            region.restore(a)
        self.assertEqual(self.calls, [])


if __name__ == "__main__":
    unittest.main()

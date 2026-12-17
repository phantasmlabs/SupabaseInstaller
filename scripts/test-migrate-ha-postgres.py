"""Use real tar archives and isolated state with PostgreSQL client test doubles."""
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile
from types import SimpleNamespace
import unittest


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name("migrate-ha-" + name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


pg = load("postgres")
storage = load("storage")


class PostgreSQL(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.root.chmod(0o700)
        self.o = SimpleNamespace(project_id="project", system_id="123", service="source", bin_dir=self.root,
                                 service_file=self.root / "service", output=self.root / "target", direction="to-cluster",
                                 storage_state=None, writers_drained=True, target_isolated=True)
        for name in ("ca", "pass"):
            p = self.root / name
            p.write_text("confidential")
            p.chmod(0o600)
        self.o.service_file.write_text("[source]\nhost=pg-a\nhostaddr=10.10.1.1\nport=5432\nuser=ha_repl\n"
                                       f"sslmode=verify-full\nsslrootcert={self.root}/ca\npassfile={self.root}/pass\n")
        self.o.service_file.chmod(0o600)
        self.calls = []
        self.bad = ""

    def invoke(self, cmd, env, timeout):
        tool = Path(cmd[0]).name
        self.assertNotIn("confidential", str((cmd, env)))
        self.assertNotIn("PGPASSWORD", env)
        self.assertEqual(env["PGSERVICEFILE"], str(self.o.service_file))
        if cmd[1] == "--version":
            return tool + " (PostgreSQL) 17.4"
        self.calls.append(tool)
        if tool == "pg_basebackup":
            self.assertIn("--wal-method=stream", cmd)
            self.assertIn("--manifest-checksums=SHA256", cmd)
            archives = Path(next(s.split("=", 1)[1] for s in cmd if s.startswith("--pgdata=")))
            archives.mkdir()
            (archives / "backup_manifest").write_text("manifest")
            if self.bad == "tablespace":
                (archives / "4321.tar").touch()
            for name, entries in [("base", {"PG_VERSION": b"17", "backup_label": b"label", "pg_tblspc": None}),
                                  ("pg_wal", {"wal": b"segment"})]:
                with tarfile.open(archives / (name + ".tar"), "w") as tar:
                    for key, data in entries.items():
                        member = tarfile.TarInfo(key)
                        if data is None:
                            member.type = tarfile.DIRTYPE
                            tar.addfile(member)
                        else:
                            member.size = len(data)
                            tar.addfile(member, io.BytesIO(data))
                    if self.bad == "escape":
                        tar.addfile(tarfile.TarInfo("../outside"))
        elif tool == "pg_controldata":
            return "Database system identifier: " + ("999" if self.bad == "id" else "123") + "\n"
        elif tool == "pg_verifybackup":
            data = Path(cmd[-1])
            self.assertEqual((data / "pg_wal/wal").read_bytes(), b"segment")
            self.assertTrue((data / "backup_manifest").exists())
            if self.bad == "verify":
                raise subprocess.CalledProcessError(1, cmd)
        else:
            self.fail("unexpected command")
        return ""

    def test_online_backup_has_distinct_receipt_and_pinned_repository(self):
        self.o.output.mkdir(mode=0o700)
        marker = self.o.output / ".ha-repository"
        marker.write_text("other/123")
        marker.chmod(0o600)
        self.o.direction = None
        self.o.writers_drained = self.o.target_isolated = False
        with self.assertRaises(pg.Blocked):
            pg.online_backup(self.o, self.invoke)
        self.assertFalse(self.calls)
        marker.write_text("project/123")
        points = [pg.online_backup(self.o, self.invoke) for _ in range(2)]
        self.assertNotEqual(points[0]["backupId"], points[1]["backupId"])
        for point in points:
            directory = self.o.output / point["backupId"]
            self.assertEqual(point["phase"], "database-backup")
            self.assertEqual(json.loads((directory / "backup.json").read_text()), point)
            self.assertFalse((directory / "migration.json").exists())
        self.bad = "verify"
        with self.assertRaises(subprocess.CalledProcessError):
            pg.online_backup(self.o, self.invoke)
        self.assertEqual(len(list(self.o.output.glob("*/backup.json"))), 2)
        self.o.direction = "to-cluster"
        with self.assertRaises(pg.Blocked):
            pg.online_backup(self.o, self.invoke)

    def test_both_directions_and_no_overwrite(self):
        for direction in ("to-cluster", "to-standalone"):
            self.o.direction = direction
            self.o.output = self.root / direction
            result = pg.capture(self.o, self.invoke)
            self.assertEqual(result["direction"], direction)
            self.assertEqual(result["phase"], "isolated")
            self.assertEqual(json.loads((self.o.output / "migration.json").read_text()), result)
            self.assertEqual(self.calls[-3:], ["pg_basebackup", "pg_controldata", "pg_verifybackup"])
            with self.assertRaises(FileExistsError):
                pg.capture(self.o, self.invoke)

    def test_abort_without_publishing(self):
        for bad in ("escape", "tablespace", "id", "verify"):
            self.o.output = self.root / bad
            self.bad = bad
            with self.assertRaises((pg.Blocked, subprocess.CalledProcessError)):
                pg.capture(self.o, self.invoke)
            self.assertFalse((self.o.output / "migration.json").exists())
            self.assertFalse((self.o.output / "pgdata").exists())

    def test_requires_verified_connection_and_drain(self):
        self.o.writers_drained = False
        with self.assertRaises(pg.Blocked):
            pg.capture(self.o, self.invoke)
        self.o.writers_drained = True
        path = self.o.service_file
        path.write_text(path.read_text().replace("verify-full", "prefer"))
        with self.assertRaises(pg.Blocked):
            pg.capture(self.o, self.invoke)
        self.assertFalse(self.calls)

    def test_storage_receipt_requires_matching_sealed_checkpoint(self):
        state_dir = self.root / "state"
        state_dir.mkdir(mode=0o700)
        self.o.storage_state = state_dir
        path = state_dir / "storage.sqlite"
        cfg = {"systemId": "123", "projectId": "project", "source": {"kind": "file"}, "target": {"kind": "s3"}}
        state = {"systemId": "123", "projectId": "project", "phase": "copying",
                 "direction": "to-cluster", "objects": {}, "plan": storage.digest(cfg), "seal": "a"*64}
        db = storage.sqlite3.connect(path)
        self.addCleanup(db.close)
        path.chmod(0o600)
        journal = storage.Journal(db)
        journal.save(state)
        with self.assertRaises(pg.Blocked):
            pg.capture(self.o, self.invoke)
        state["phase"] = "sealed"
        journal.save(state)
        self.o.direction = "to-standalone"
        with self.assertRaises(pg.Blocked):
            pg.capture(self.o, self.invoke)
        self.o.direction = "to-cluster"
        receipt = pg.capture(self.o, self.invoke)
        self.assertEqual(receipt["storageSeal"], state["seal"])
        receipt["storageSeal"] = "f"*64
        with self.assertRaises(storage.Blocked):
            storage.run("handoff", cfg, state_dir, None, None, postgres=receipt)


if __name__ == "__main__":
    unittest.main()

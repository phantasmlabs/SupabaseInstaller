"""Regression coverage for systemd DynamicUser credential projections."""
import os
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import standard_credentials as credentials
import v3_joint_assets as assets


class Projection(unittest.TestCase):
    def test_dynamic_catalog_requires_all_open_inodes_and_exclusive_manager_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)/"123"
            (proc/"fd").mkdir(parents=True)
            (proc/"fdinfo").mkdir()
            db = Path(tmp)/"manager.db"
            for number,suffix in enumerate(("","-wal","-shm",".worker.lock")):
                path = Path(str(db)+suffix)
                path.touch(mode=0o600)
                (proc/"fd"/str(number)).symlink_to(path)
            info = proc/"fdinfo"/"3"
            lease = f"lock: 1: FLOCK ADVISORY WRITE 123 00:03:{path.stat().st_ino} 0 EOF\n"
            def verify():
                return credentials._open_catalog(proc,db,db,os.getuid())
            for bad in ("",lease.replace("123 ","456 "),lease.replace("WRITE","READ")):
                info.write_text(bad)
                with self.assertRaises(ValueError):
                    verify()
            info.write_text(lease)
            self.assertEqual(len(verify()),4)
            with self.assertRaises(ValueError):
                credentials._open_catalog(proc,db,db,os.getuid()+1)
            wal = Path(str(db)+"-wal")
            wal.chmod(0o640)
            with self.assertRaises(ValueError):
                verify()
            wal.chmod(0o600)
            os.link(wal,wal.with_name("other"))
            with self.assertRaises(ValueError):
                verify()
            wal.with_name("other").unlink()
            (proc/"fd"/"1").unlink()
            with self.assertRaises(ValueError):
                verify()

    def test_dynamic_database_is_not_a_generic_private_file_exception(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            db = root/"manager.db"
            db.touch(mode=0o600)
            for name in ("binding","master","token"):
                (root/name).write_bytes(b"YWJj")
                (root/name).chmod(0o600)
            with patch.object(credentials,"DATABASE",db),patch.object(credentials,"CONFIG",root), \
                 patch.object(credentials,"live_catalog",return_value=("live",)) as live:
                for path,key in [(root/"foreign",b"abc"),(root/"binding",b"bad")]:
                    with self.assertRaises(ValueError):
                        assets.database_pin(db,path,key)
                live.assert_not_called()
                self.assertEqual(assets.database_pin(db,root/"binding",b"abc"),("live",))
                live.assert_called_once_with(b"YWJj",b"YWJj",b"YWJj")
                link = root/"link"
                link.symlink_to(db)
                with self.assertRaises(ValueError):
                    assets.database_pin(link,root/"binding",b"abc")
                db.chmod(0o640)
                with self.assertRaises(ValueError):
                    assets.private(db)

    def test_private_files_stay_content_bound(self):
        with tempfile.TemporaryDirectory() as temp:
            proc = Path(temp)
            directory = proc / "root" / credentials.DIRECTORY.relative_to("/")
            directory.mkdir(parents=True)
            token = directory/"token"
            token.write_bytes(b"abc")
            token.chmod(0o400)
            self.assertTrue(credentials.matches("token", b"abc", proc=proc))
            self.assertFalse(credentials.matches("token", b"def", proc=proc))
            token.chmod(0o440)
            self.assertFalse(credentials.matches("token", b"abc", proc=proc))
            token.chmod(0o400)
            os.link(token, directory/"copy")
            self.assertFalse(credentials.matches("token", b"abc", proc=proc))
            token.unlink()
            token.symlink_to("copy")
            self.assertFalse(credentials.matches("token", b"abc", proc=proc))

    def test_exact_service_acl_only(self):
        acl = bytes.fromhex("0200000001000400ffffffff020004007ffd000004000000ffffffff10000400ffffffff20000000ffffffff")
        info = SimpleNamespace(st_mode=0o100440, st_uid=0, st_gid=0)
        fs = SimpleNamespace(f_flag=os.ST_RDONLY)
        with patch.object(os, "fstat", return_value=info), patch.object(os, "fstatvfs", return_value=fs), \
             patch.object(os, "getxattr", return_value=acl, create=True) as read:
            self.assertTrue(credentials._restricted(3, 64895, 4))
            self.assertFalse(credentials._restricted(3, 64896, 4))
            self.assertFalse(credentials._restricted(3, 64895, 5))
            self.assertFalse(credentials._restricted(3, 0, 4))
            fs.f_flag = 0
            self.assertFalse(credentials._restricted(3, 64895, 4))
            fs.f_flag = os.ST_RDONLY
            for bad in (acl[:-1], acl+acl[12:20], acl[:22]+b"\x04"+acl[23:], acl[:38]+b"\x04"+acl[39:]):
                read.return_value = bad
                self.assertFalse(credentials._restricted(3, 64895, 4))

    def test_read_only_mount_is_bound_to_device_and_service(self):
        with tempfile.TemporaryDirectory() as tmp:
            mountinfo = Path(tmp)/"mountinfo"
            record = f"1 2 0:12 / {credentials.DIRECTORY} ro,nosuid,nodev,noexec - tmpfs tmpfs rw\n"
            mountinfo.write_text(record)
            device = os.makedev(0, 12)
            self.assertTrue(credentials._mount(Path(tmp), device))
            self.assertFalse(credentials._mount(Path(tmp), os.makedev(0, 13)))
            for value in (record.replace(" ro,", " rw,"), record*2, record.replace("tmpfs", "ext4"),
                          record.replace("standard-manager", "other"), record.replace(",nodev", "")):
                mountinfo.write_text(value)
                self.assertFalse(credentials._mount(Path(tmp), device))

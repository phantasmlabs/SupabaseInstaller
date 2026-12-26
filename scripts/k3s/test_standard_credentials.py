"""Regression coverage for systemd DynamicUser credential projections."""
import os
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import standard_credentials as credentials


class Projection(unittest.TestCase):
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

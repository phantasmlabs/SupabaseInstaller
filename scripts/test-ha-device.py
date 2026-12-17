#!/usr/bin/env python3
"""Local negative-path tests. No elevated privileges or hardware required."""
from pathlib import Path
import stat
import struct
import tempfile
import types
import unittest
from unittest.mock import patch
from uuid import UUID

d = types.ModuleType("device")
exec(Path(__file__).with_name("ha-device.py").read_text(), d.__dict__)
guest = "11111111-2222-3333-4444-555555555555"
vol = "aaaa1111-2222-3333-4444-555555555555"
target = {"Host": "a" * 32 + "/" + guest, "Volume": vol, "Previous": {"Timeline": 1}}


class TestAdapter(unittest.TestCase):
    def test_duplicate_json(self):
        with self.assertRaises(ValueError):
            d.decode(b'{"Host":1,"Host":2}')

    def test_mask(self):
        unit = "supabase-kvm-" + guest + ".service"
        fields = f"Id={unit}\nLoadState=masked\nActiveState=inactive\nSubState=dead\nMainPID=0\nUnitFileState=masked\nNeedDaemonReload=no"
        props = types.SimpleNamespace(st_uid=0, st_mode=stat.S_IFLNK, st_ino=5, st_dev=1, st_ctime_ns=7)
        with patch.object(Path, "lstat", return_value=props), patch.object(d.os, "readlink", return_value="/dev/null"), patch.object(d, "command") as read:
            read.return_value = fields
            self.assertEqual(d.stopped(guest), (1, 5, 7))
            for old, new in (("inactive", "active"), ("masked", "masked-runtime"),
                             ("=0", "=5"), ("=no", "=yes")):
                read.return_value = fields.replace(old, new)
                with self.assertRaises(ValueError):
                    d.stopped(guest)

    def test_subvol(self):
        info = bytearray(504)
        info[296:312] = UUID(vol).bytes
        struct.pack_into("<Q", info, 280, 77)
        with tempfile.TemporaryDirectory() as tmp, patch.object(d.os, "fstat", return_value=types.SimpleNamespace(st_ino=256)), patch.object(d.fcntl, "ioctl") as ioctl:
            path = Path(tmp).resolve()
            ioctl.side_effect = [bytes(info), bytes(8)]
            with self.assertRaises(ValueError):
                d.volume(path, vol)
            ioctl.side_effect = [bytes(info), struct.pack("<Q", 2)]
            with self.assertRaises(ValueError):
                d.volume(path, guest)
            ioctl.side_effect = [bytes(info), struct.pack("<Q", 2)]
            self.assertEqual(d.volume(path, vol), 77)

    def test_interlock(self):
        obj = {"Target": target, "Acquisition": "1" * 64}
        lock = (obj, [1, 2, 3])
        with patch.object(d, "protected", return_value=lock) as read, patch.object(d, "volume", return_value=8), patch.object(d, "stopped", return_value=(1, 2, 3)), patch.object(Path, "read_text", return_value="a" * 32):
            first = d.inspect(target, Path("/db"))
            obj["Acquisition"] = "2" * 64
            self.assertNotEqual(d.inspect(target, Path("/db")), first)
            read.side_effect = [lock, (obj, [1, 2, 4])]
            with self.assertRaises(ValueError):
                d.inspect(target, Path("/db"))

    def test_wal_bracket(self):
        cfg = {"Target": target, "Data": "/db"}
        request = {"Target": target, "Nonce": "a", "HoldID": ""}
        with patch.object(d, "protected", return_value=(cfg, ())), patch.object(d, "inspect", return_value="a") as read, patch.object(d, "final_wal", return_value=89):
            self.assertEqual(d.handle("power-state", request)["Result"]["HoldID"], "a")
            with self.assertRaises(ValueError):
                d.handle("final-wal", request)
            request["HoldID"] = "a"
            self.assertEqual(d.handle("final-wal", request)["Result"]["LSN"], 89)
            read.side_effect = ["a", "b"]
            with self.assertRaises(ValueError):
                d.handle("final-wal", request)

    def test_ambiguous_wal(self):
        for err in (b"", b"CRC mismatch", b"pg_waldump: error: error in WAL record at 0/1234: invalid record length at 0/2222: expected at least 24, got 0\n"):
            p = types.SimpleNamespace(returncode=1, stdout=b"WAL statistics between 0/1234 and 0/3333:\n", stderr=err)
            with self.assertRaises(ValueError):
                d.checked_output(d.PG / "pg_waldump", p)


if __name__ == "__main__":
    unittest.main()

#!/usr/bin/env python3
"""Simulated supervisor and kernel probes only. No privileged operations."""
from contextlib import ExitStack
from pathlib import Path
import stat
import struct
import types
import unittest
from unittest.mock import patch
from uuid import UUID

h = types.ModuleType("hold")
exec(Path(__file__).with_name("ha-hold.py").read_text(), h.__dict__)
guest = "11111111-2222-3333-4444-555555555555"
target = {"Host": "a"*32 + "/" + guest, "Volume": "22222222-2222-3333-4444-555555555555",
          "Previous": {"Scope": "sbi-ha-"+"1"*32, "SystemID": "123", "Seat": "B",
                       "Cluster": 42, "Revision": 159, "Lease": 234, "Timeline": 3}}
cfg = {"Target": target, "Data": "/srv/pgdata"}
vm = "supabase-kvm-" + guest + ".service"
export = "supabase-export-" + guest + ".service"


class Hold(unittest.TestCase):
    def setUp(self):
        self.stack = ExitStack()
        self.addCleanup(self.stack.close)
        # No subprocess, ioctl or filesystem mutation may escape these doubles.
        self.run = self.mock(h.subprocess, "run", side_effect=AssertionError)
        self.ioctl = self.mock(h.fcntl, "ioctl", side_effect=AssertionError)
        self.mock(h.fcntl, "flock")
        self.mock(h.os, "open", return_value=77)
        for name in ("close", "fsync", "fchown", "fchmod", "umask"):
            self.mock(h.os, name)
        self.mock(h.os, "write", side_effect=lambda _, data: len(data))
        self.mock(h, "sync_volume", side_effect=AssertionError)

    def mock(self, obj, name, **kw):
        return self.stack.enter_context(patch.object(obj, name, **kw))

    def fixture(self):
        self.calls = []
        self.files = {}
        self.stopped = set()
        self.readonly = False
        self.mock(h, "configuration", return_value=cfg)
        self.mock(h, "exists", side_effect=lambda n: n in self.files)
        self.status = self.mock(h, "unit_status", side_effect=lambda u, resume: u in self.stopped)
        self.volume = self.mock(h, "volume", side_effect=lambda *_: 2 if self.readonly else 0)

        def stop(unit):
            self.calls.append(unit)
            self.stopped.add(unit)

        def seal(*_):
            self.assertEqual(self.stopped, {vm, export})
            self.calls.append("readonly")
            self.readonly = True

        def record(directory, name, group, create, seal=False):
            if create is not None:
                self.assertNotIn(name, self.files)
                self.calls.append(name)
                self.files[name] = create
            if name == "hold.json":
                self.assertTrue(seal)
            return self.files[name]

        self.stop = self.mock(h, "mask_and_stop", side_effect=stop)
        self.seal = self.mock(h, "seal_volume", side_effect=seal)
        self.mock(h, "record", side_effect=record)

    def test_order_and_idempotent(self):
        self.fixture()
        h.acquire(1, 2, 3, cfg)
        self.assertEqual(self.calls, ["intent.json", vm, export, "readonly", "hold.json"])
        lock = self.files["hold.json"]
        self.assertEqual(lock["Target"], target)
        self.assertRegex(lock["Acquisition"], "^[0-9a-f]{64}$")
        self.calls.clear()
        h.acquire(1, 2, 3, cfg)
        self.assertEqual(self.calls, [])
        self.assertEqual(self.files["hold.json"], lock)

    def test_partial_stop_keeps_intent(self):
        self.fixture()
        self.stop.side_effect = OSError()
        with self.assertRaises(OSError):
            h.acquire(1, 2, 3, cfg)
        self.assertEqual(self.calls, ["intent.json"])
        self.files["intent.json"]["Config"] = "changed"
        with self.assertRaises(ValueError):
            h.acquire(1, 2, 3, cfg)
        self.assertNotIn("hold.json", self.files)

    def test_failed_flush_cannot_publish(self):
        self.fixture()
        self.seal.side_effect = OSError()
        with self.assertRaises(OSError):
            h.acquire(1, 2, 3, cfg)
        self.assertEqual(self.calls, ["intent.json", vm, export])

    def test_drift_before_publication(self):
        self.fixture()
        h.configuration.return_value = {}
        with self.assertRaises(ValueError):
            h.acquire(1, 2, 3, cfg)
        self.assertNotIn("hold.json", self.files)

    def test_no_repair_broken_hold(self):
        self.fixture()
        h.acquire(1, 2, 3, cfg)
        self.stopped.remove(vm)
        self.calls.clear()
        with self.assertRaises(ValueError):
            h.acquire(1, 2, 3, cfg)
        self.assertFalse(self.calls)

    def test_wrong_volume_no_side_effect(self):
        self.fixture()
        self.volume.side_effect = ValueError
        with self.assertRaises(ValueError):
            h.acquire(1, 2, 3, cfg)
        self.assertFalse(self.calls)

    def test_persistent_start_veto(self):
        self.mock(h.sys, "platform", new="linux")
        self.mock(h.os, "geteuid", return_value=0)
        self.mock(h.os, "uname", return_value=types.SimpleNamespace(machine="aarch64"))
        self.mock(h, "trusted_directory")
        self.mock(h.grp, "getgrnam", return_value=types.SimpleNamespace(gr_gid=333))
        self.mock(Path, "stat", return_value=types.SimpleNamespace(st_gid=333, st_mode=0o750))
        exists = self.mock(h, "exists", return_value=False)
        h.main(["allow"])
        for name in ("intent.json", "hold.json"):
            exists.side_effect = lambda n: n == name
            with self.assertRaises(ValueError):
                h.main(["allow"])
        self.mock(h, "configuration", return_value=cfg)
        for args in (["acquire", "bad"], ["release"], [], ["acquire"]):
            with self.assertRaises(ValueError):
                h.main(args)

    def test_seal_flags(self):
        h.sync_volume.side_effect = None
        self.mock(h, "volume", side_effect=[4, 6])
        self.ioctl.side_effect = None
        h.seal_volume(2, cfg)
        self.ioctl.assert_called_once_with(2, h.SET_RO, struct.pack("<Q", 6))
        self.assertEqual(h.sync_volume.call_count, 2)

    def test_volume_uuid(self):
        info = bytearray(504)
        info[296:312] = UUID(target["Volume"]).bytes
        s = types.SimpleNamespace(st_mode=stat.S_IFDIR, st_dev=8, st_ino=256)
        self.mock(h.os, "fstat", return_value=s)
        self.mock(h.os, "stat", return_value=s)
        self.ioctl.side_effect = [bytes(info), struct.pack("<Q", 2), bytes(504)]
        self.assertEqual(h.volume(2, cfg), 2)
        with self.assertRaises(ValueError):
            h.volume(2, cfg)

    def test_masked_unit_with_live_processes(self):
        fields = f"Id={vm}\nLoadState=masked\nActiveState=inactive\nSubState=dead\nMainPID=0\nUnitFileState=masked\nNeedDaemonReload=no"
        self.mock(h, "systemctl", return_value=fields)
        self.mock(Path, "lstat", return_value=types.SimpleNamespace(st_mode=stat.S_IFLNK, st_uid=0))
        self.mock(h.os, "readlink", return_value="/dev/null")
        self.mock(h, "empty_group", return_value=False)
        self.assertFalse(h.unit_status(vm, True))

    def test_missing_immutable_refused(self):
        self.mock(h, "read_json", return_value={})
        self.ioctl.side_effect = [bytes(8), bytes(8), bytes(8)]
        with self.assertRaises(ValueError):
            h.record(1, "hold.json", 3, {}, True)
        self.assertEqual(self.ioctl.call_args_list[1].args, (77, h.SET_FLAGS, struct.pack("<Q", 16)))


if __name__ == "__main__":
    unittest.main()

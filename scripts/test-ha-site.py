"""Exercise real authority and include files, simulate Linux runtime and live proofs."""
import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("site_adapter", Path(__file__).with_name("ha-site.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class TestEnvironment(unittest.TestCase):
    def test_root_home_only_for_rebuild(self):
        with patch.object(m.subprocess, "run") as run, patch.object(m.os, "geteuid", return_value=0):
            m.command(["/usr/bin/python3", "-I", "-B", "/secure/rebuild.py"])
            self.assertEqual(run.call_args.kwargs["env"]["HOME"], m.pwd.getpwuid(0).pw_dir)
            self.assertNotIn("SSH_AUTH_SOCK", run.call_args.kwargs["env"])
            m.command(["/secure/guard"])
            self.assertNotIn("HOME", run.call_args.kwargs["env"])


class TestSite(unittest.TestCase):
    def setUp(self):
        d = tempfile.TemporaryDirectory()
        self.addCleanup(d.cleanup)
        self.root = Path(d.name).resolve()
        self.root.chmod(0o700)
        self.include = self.root / "route.conf"
        self.cfg = dict(source="10.1.1.2:8080", target="10.2.1.2:8080", include=str(self.include),
                        writers=dict(source=["supabase-source.service"], target=["supabase-target.service"]),
                        healthPath="/health")
        for k in ("signingFile", "pgsodiumFile", "guard", "planFile", "rebuild", "rebuildConfig", "control", "controlConfig"):
            path = self.root/k
            path.write_bytes(k.encode())
            self.cfg[k] = str(path)
            self.cfg[k+"SHA256"] = m.digest(path.read_bytes())
        self.cfg["rebuild"] = str(self.root/"ha-rebuild.py")
        Path(self.cfg["rebuild"]).write_bytes(b"rebuild")
        self.enroll()
        self.plan = dict(origin="https://bee.example.org", systemId="123", direction="to-cluster",
                         projectId="bee", signingSHA256=m.digest(b"signingFile"),
                         pgsodiumSHA256=m.digest(b"pgsodiumFile"))
        self.clone = self.root/"clone"
        self.clone.mkdir()
        self.init()
        self.disabled, self.calls = set(), []
        self.stale, self.bad, self.fail = False, {}, False
        for name in ("command", "probe"):
            ctx = patch.object(m, name, getattr(self, name))
            ctx.start()
            self.addCleanup(ctx.stop)

    def enroll(self):
        self.enrollment = dict(controller="new-controller", witness="independent", clusterId="1234",
                               targetUnits=self.cfg["writers"]["target"], rebuildConfig=self.cfg["rebuildConfig"],
                               rebuildSHA256=self.cfg["rebuildConfigSHA256"])
        raw = m.encode(self.enrollment)
        Path(self.cfg["controlConfig"]).write_bytes(raw)
        self.cfg["controlConfigSHA256"] = m.digest(raw)

    def init(self):
        raw = m.encode(self.plan)
        Path(self.cfg["planFile"]).write_bytes(raw)
        self.cfg["plan"] = m.digest(raw)
        self.req = dict(self.plan, plan=self.cfg["plan"], attempt="a"*32, nonce="b"*32,
                        manifest=None, clone=None, seal=None, fence=None)
        self.include.write_bytes(m.snippet(self.cfg, "source")[0])

    def probe(self, origin, path):
        if path == "/health":
            return b"healthy"
        if self.stale:
            return b"stale"
        return self.include.read_bytes().split(b'return 200 "')[1].split(b'"')[0]

    def command(self, args, payload=None):
        self.calls.append(args)
        if payload:
            return m.encode(dict({**payload, "source": "active" if payload["operation"] in
                ("acquire", "isolate", "abort", "discarded") and payload["direction"] != "region"
                or payload["operation"] == "inspect" and not self.disabled.intersection(self.cfg["writers"]["source"])
                and payload["direction"] != "region" else "fenced",
                "target": "active" if payload["operation"] in ("activate", "active") else "isolated",
                "fence": "term1", "exclusive": True, "drained": True, "verified": True, "caughtUp": True,
                "externalFence": True, "oldRegionDenied": True, "credentialsVerified": True, "discarded": True},
                **self.bad))
        if args[0] == "/usr/bin/python3" and args[3] == self.cfg["control"]:
            return m.encode({**self.req, **self.enrollment, "phase": "stopped" if args[4] == "stop" else "armed",
                             "controller": "new-controller", "witness": "independent", "term": getattr(self, "term", "1")})
        if args[0] == "/usr/bin/python3":
            return m.encode({**self.req, "phase": "running", "primary": "A", "standbys": ["B","C"],
                             "caughtUp": True})
        if self.fail and args[1] == "restart":
            raise TimeoutError()
        if args[1] == "mask":
            self.disabled.add(args[-1])
        if args[1] == "enable":
            self.disabled.discard(args[-1])
        if args[1] == "show":
            if args[-1] in self.disabled:
                return b"UnitFileState=masked\nActiveState=inactive"
            return b"ActiveState=active\nUnitFileState=enabled"
        return b""

    def go(self, action):
        self.req["action"] = action
        return m.Site(self.cfg, self.req.copy(), self.root).run()

    def prepare(self):
        self.assertEqual(self.go("isolate")["route"], "source")
        self.req["fence"] = self.go("drain")["fence"]
        self.req.update(clone=str(self.clone), manifest="e"*64)
        (self.clone/"migration.json").write_bytes(m.encode(dict(self.plan, phase="isolated", manifestSHA256="e"*64)))
        self.assertEqual(self.go("inspect")["route"], "closed")
        self.assertTrue(self.go("start")["verified"])

    def test_switch_and_reject_late_abort(self):
        self.prepare()
        self.assertTrue(self.go("switch")["healthy"])
        self.assertEqual(self.go("inspect")["route"], "target")
        self.assertEqual(self.disabled, {"supabase-source.service"})
        with self.assertRaises(ValueError):
            self.go("abort")
        self.disabled.clear()
        with self.assertRaises(ValueError):
            self.go("inspect")

    def test_lost_switch_cannot_abort_and_can_resume(self):
        self.prepare()
        self.fail = True
        with self.assertRaises(TimeoutError):
            self.go("switch")
        with self.assertRaises(ValueError):
            self.go("abort")
        self.fail = False
        self.assertTrue(self.go("switch")["healthy"])

    def test_abort_and_late_start(self):
        self.prepare()
        self.assertTrue(self.go("abort")["discarded"])
        self.assertEqual(self.go("abort")["route"], "source")
        with self.assertRaises(ValueError):
            self.go("start")

    def test_no_mutation_on_stale_or_mismatched_identity(self):
        self.stale = True
        with self.assertRaises(ValueError):
            self.go("isolate")
        self.stale = False
        self.req["systemId"] = "0"
        with self.assertRaises(ValueError):
            self.go("isolate")
        self.assertFalse(self.disabled)

    def test_remote_guard_pins_host(self):
        key = self.root/"client"
        key.write_bytes(b"fake")
        key.chmod(0o600)
        hosts = self.root/"hosts"
        hosts.write_bytes(b"fixture")
        cfg = dict(guardPeer="guard@control.internal", guardKey=str(key), guardKnownHosts=str(hosts),
                   guardKnownHostsSHA256=m.digest(hosts.read_bytes()))
        args = m.guard_command(cfg)
        self.assertIn("StrictHostKeyChecking=yes", args)
        self.assertEqual(args[-2], cfg["guardPeer"])
        hosts.write_bytes(b"changed")
        with self.assertRaises(ValueError):
            m.guard_command(cfg)

    def test_changed_boundary_blocks_switch(self):
        self.prepare()
        self.bad["fence"] = "term2"
        with self.assertRaises(ValueError):
            self.go("switch")
        self.assertEqual(self.include.read_bytes(), m.snippet(self.cfg, "closed")[0])
        self.bad.clear()
        self.req["attempt"] = "c"*32
        with self.assertRaises(ValueError):
            self.go("switch")

    def test_region_pending_real_external_proof(self):
        self.plan.update(direction="region", recovery=str(self.clone), manifestSHA256="b"*64, destination="c"*64)
        self.init()
        self.req.update(clone=str(self.clone), manifest="b"*64, objects=2, catalog="a"*64)
        (self.clone/"isolated.json").write_bytes(m.encode(dict(self.req, phase="isolated")))
        with self.assertRaises(ValueError):
            self.go("fence")
        self.assertFalse(self.calls)
        self.include.write_bytes(m.snippet(self.cfg, "closed")[0])
        self.bad["oldRegionDenied"] = False
        with self.assertRaises(ValueError):
            self.go("fence")
        self.assertFalse(self.disabled)
        self.bad.clear()
        self.req["fence"] = self.go("fence")["fence"]
        self.assertTrue(self.go("start")["verified"])
        self.term = "2"
        with self.assertRaises(ValueError):
            self.go("switch")
        self.assertEqual(self.include.read_bytes(), m.snippet(self.cfg, "closed")[0])
        self.term = "1"
        self.assertTrue(self.go("switch")["healthy"])
        self.assertTrue(any(x[0] == "/usr/bin/python3" and x[4] == "start" for x in self.calls))
        self.assertTrue(m.monitor(self.cfg, self.root)["healthy"])
        self.bad["oldRegionDenied"] = False
        with self.assertRaises(ValueError):
            m.monitor(self.cfg, self.root)
        self.assertIn("supabase-target.service", self.disabled)
        self.assertEqual(self.include.read_bytes(), m.snippet(self.cfg, "closed")[0])
        self.bad.clear()
        for operation in ("abort", "switch"):
            with self.assertRaises(ValueError):
                self.go(operation)
        state = m.json.loads((self.root / "authority.json").read_bytes())
        self.term = "9"
        with self.assertRaises(ValueError):
            m.Site(self.cfg, state["monitor"], self.root).restore_traffic()
        self.assertIn("supabase-target.service", self.disabled)
        self.term = "1"
        self.assertTrue(m.Site(self.cfg, state["monitor"], self.root).restore_traffic()["healthy"])


if __name__ == "__main__":
    unittest.main()

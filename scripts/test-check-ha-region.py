"""Offline regional delivery checks with local recovery, app and witness fixtures."""
from contextlib import redirect_stdout
import importlib.util
import io
import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("check", Path(__file__).with_name("check-ha-region.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
ctrl = m.load("ha-region-control")


class Delivery(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.control = m.load("test-ha-region-control").Control()
        self.addCleanup(self.control.doCleanups)
        self.control.setUp(start=False)
        self.tls = dict(endpoint="https://lease.example:2379",
                        **{k: self.write(k, b"local") for k in ("ca", "cert", "key")})
        for target in ("subprocess.run", "socket.getaddrinfo", "socket.socket.connect"):
            handle = self.enter_patch(patch(target, side_effect=AssertionError("unexpected I/O")))
            self.addCleanup(handle.assert_not_called)
        self.enter_patch(patch.object(m.ssl, "create_default_context"))

    def enter_patch(self, ctx):
        self.addCleanup(ctx.stop)
        return ctx.start()

    def write(self, name, value):
        path = self.root / name
        path.write_bytes(value if isinstance(value, bytes) else ctrl.encode(value))
        path.chmod(0o600)
        return str(path)

    def test_witness(self):
        cfg = dict(self.control.wcfg, **self.tls)
        Path(cfg["proof"]).chmod(0o700)
        m.witness(ctrl, cfg, None)
        Path(cfg["proof"]).write_bytes(b"drift")
        self.assertRaises(ValueError, m.witness, ctrl, cfg, None)
        cfg.pop("proof")
        cfg.pop("proofSHA256")
        cfg["proofSSH"] = dict(ssh="guard@guard.example", sshKey=cfg["key"], knownHosts=cfg["ca"])
        m.witness(ctrl, cfg, None)
        Path(cfg["key"]).chmod(0o644)
        self.assertRaises(ValueError, m.witness, ctrl, cfg, None)

    def test_site(self):
        host = m.load("test-ha-site").TestSite()
        self.addCleanup(host.doCleanups)
        host.setUp()
        control = self.control
        rig = control.rig
        host.cfg["pgsodiumFile"] = str(Path(rig.cfg["credentials"]) / "pgsodium_root.key")
        host.plan.update(projectId=rig.cfg["projectId"], direction="region", recovery=str(rig.a.target),
                         pgsodiumSHA256=rig.cfg["pgsodiumSHA256"], destination=rig.cfg["destination"],
                         manifestSHA256=control.a.manifest_sha256)
        control.cfg.update(ssh="check@witness.example", sshKey=self.tls["key"], knownHosts=self.tls["ca"])
        host.cfg.update(authority=str(host.root), rebuildConfig=control.cfg["rebuildConfig"],
                        rebuildConfigSHA256=control.cfg["rebuildSHA256"],
                        controlConfig=self.write("control", control.cfg),
                        controlConfigSHA256=ctrl.digest(ctrl.encode(control.cfg)))
        for script in m.BASE.glob("*.py"):
            if script.name.startswith(("ha-", "migrate-ha-")):
                shutil.copy(script, self.root)
        self.enter_patch(patch.object(m, "BASE", self.root))
        for k, f in (("control", "ha-region-control.py"), ("rebuild", "ha-rebuild.py")):
            host.cfg[k] = str(m.BASE / f)
            host.cfg[k+"SHA256"] = ctrl.digest(Path(host.cfg[k]).read_bytes())
        host.cfg["writers"]["target"] = control.cfg["targetUnits"]
        Path(host.cfg["guard"]).chmod(0o700)
        host.init()
        host.include.write_bytes(m.load("ha-site").snippet(host.cfg, "closed")[0])
        path = self.write("site", host.cfg)
        m.site(ctrl, host.cfg, path)
        self.assertFalse((host.root / "authority.json").exists())
        host.include.write_bytes(b"drift")
        with self.assertRaises(Exception):
            m.site(ctrl, host.cfg, path)

    def test_guard(self):
        a = m.load("test-ha-region-apps").Apps()
        self.addCleanup(a.doCleanups)
        a.setUp()
        g = m.load("ha-guard")
        g.CONFIG = g.STATE = self.root
        load = m.load
        self.enter_patch(patch.object(m, "load", side_effect=lambda n: g if n == "ha-guard" else load(n)))
        a.s3.update(kind="s3", endpoint="https://s3.eu.amazonaws.com")
        a.services["storage"]["environment"]["GLOBAL_S3_ENDPOINT"] = a.s3["endpoint"]
        a.save()
        ident = {k: a.req[k] for k in g.IDENTITY}
        a.db["destination"] = ident["destination"] = ctrl.digest(ctrl.encode(a.s3))
        a.db["pgsodiumSHA256"] = ident["pgsodiumSHA256"] = ctrl.digest(b"pg")
        manifest = dict(format="ha-region-1", catalog=ident["catalog"], tenant=a.s3["tenant"],
                        database=dict(projectId="demo", systemId="123"), objects=[{}]*ident["objects"])
        ident["manifest"] = ctrl.digest(ctrl.encode(manifest))
        cfg = dict(identity=ident, control=self.control.cfg, lease=self.tls, sourceInstances=["i-"+"1"*17],
                   account="1"*12, awsRegion="eu", sourceUser="old", targetUser="new",
                   sourceUserId="old-id", targetUserId="new-id", appsConfig=self.write("app", a.cfg),
                   appsConfigSHA256=ctrl.digest(ctrl.encode(a.cfg)), manifestFile=self.write("manifest", manifest),
                   appsSHA256=ctrl.digest((m.BASE / "ha-region-apps.py").read_bytes()),
                   targetObjectARN="arn:aws:s3:::store/" + a.s3["tenant"] + "/guard",
                   signingFile=self.write("sign", b"s"*40), pgsodiumFile=self.write("pg", b"pg"))
        path = Path(self.write(ident["plan"]+".json", cfg))
        m.guard(ctrl, cfg, path)
        a.path.write_bytes(b"drift")
        with self.assertRaises(Exception):
            m.guard(ctrl, cfg, path)

    def test_redaction_and_dependencies(self):
        path = self.write("witness", b'{"secret":"do-not-print","secret":2}')
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(m.main(["witness", "--config", path]), 1)
        self.assertEqual(json.loads(out.getvalue()), dict(role="witness", stage="config", status="blocked"))
        with patch.object(m.shutil, "which", return_value=None):
            self.assertRaises(ValueError, m.dependencies, "site", {})


if __name__ == "__main__":
    unittest.main()

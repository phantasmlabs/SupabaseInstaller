"""Local region recovery through the real site, authority, controller, witness and app orchestration."""
import importlib.util
from pathlib import Path
from types import SimpleNamespace
import unittest
import sqlite3
import subprocess
from unittest.mock import patch


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


election = load("test-ha-region-election")
reporter = load("ha-region-report")
apps = load("test-ha-region-apps")
controller = load("test-ha-region-control")
guard = load("ha-guard")
site = load("test-ha-site")
cutover = load("ha-cutover")
rebuild = load("ha-rebuild")


class Chain(unittest.TestCase):
    def test_restore_fence_rebuild_and_commit(self):
        run = election.Election()
        self.addCleanup(run.doCleanups)
        run.setUp(start=False)
        control = run.case
        host = site.TestSite()
        app = apps.Apps()
        for fixture in (host, app):
            self.addCleanup(fixture.doCleanups)
            fixture.setUp()
        source = control.rig
        receipt = rebuild.read_json(source.a.target / "isolated.json")
        host.cfg["pgsodiumFile"] = str(Path(source.cfg["credentials"]) / "pgsodium_root.key")
        host.plan.update(projectId=receipt["projectId"], direction="region", recovery=str(source.a.target),
                         pgsodiumSHA256=source.cfg["pgsodiumSHA256"],
                         destination=receipt["destination"], manifestSHA256=receipt["manifestSHA256"])
        host.cfg.update(rebuildConfig=control.cfg["rebuildConfig"], rebuildConfigSHA256=control.cfg["rebuildSHA256"],
                        controlConfig=str(control.a.config), controlConfigSHA256=site.m.digest(control.a.config.read_bytes()))
        host.cfg["writers"]["target"] = control.cfg["targetUnits"]
        host.cfg["target"] = app.cfg["target"]
        Path(host.cfg["signingFile"]).write_bytes(b"s"*40)
        host.plan["signingSHA256"] = app.req["signingSHA256"]
        host.plan["origin"] = app.req["origin"]
        host.cfg["authority"] = str(host.root)
        host.init()
        report_config = dict(site=str(host.root/"site.json"), key=str(host.root/"sign.pem"))
        Path(report_config["site"]).write_bytes(site.m.encode(host.cfg))
        Path(report_config["site"]).chmod(0o600)
        subprocess.run(["openssl", "genpkey", "-algorithm", "ed25519", "-out", report_config["key"]], check=True)
        Path(report_config["key"]).chmod(0o600)
        app.db = source.cfg
        app.cfg.update(rebuild=source.cfg, plan=host.cfg["plan"],
                       s3=dict(kind="s3", region="eu-west-1", endpoint="https://s3.eu-west-1.amazonaws.com", bucket="store", tenant="a"*32, service="catalog"))
        app.services["storage"]["environment"].update(GLOBAL_S3_ENDPOINT=app.cfg["s3"]["endpoint"], REGION="eu-west-1")
        for role, (key, _, _) in apps.m.ROLES.items():
            env = app.services[role]["environment"]
            env[key] = env[key].replace("restore-a:", source.cfg["prefix"] + "-a:")
        app.save()
        host.include.write_bytes(site.m.snippet(host.cfg, "closed")[0])
        opts = SimpleNamespace(action="stage", state=host.root/"cutover", plan=Path(host.cfg["planFile"]),
                               confirm=receipt["projectId"], adapter=Path(site.m.__file__).resolve())
        opts.state.mkdir(mode=0o700)
        calls = []

        db = sqlite3.connect(":memory:")
        self.addCleanup(db.close)
        authority = dict(control=control.cfg, lease={}, identity={**host.plan, "upstream": host.cfg["target"], "manifest": receipt["manifestSHA256"],
                                   "plan": host.cfg["plan"], "clone": str(source.a.target),
                                   "catalog": receipt["catalog"], "objects": receipt["objects"]})
        class Cloud:
            def election(self):
                def lookup(cfg, path, body):
                    self_test.assertEqual(path, "kv/range")
                    return dict(kvs=[control.keys[body["key"]]])
                guard.verify_election(authority, self.req, lookup)
            def lease(self):
                guard.live_term(authority, self.req, control.rpc)
            def __init__(self, cfg, req, proof=False):
                self.req = req
                if proof and control.reject:
                    raise ValueError("independent verification unavailable")
            def instances(self, stop=False):
                if host.bad:
                    raise ValueError("source no longer isolated")
            def permission(self, side, opened=False, change=False):
                if side == "source":
                    self_test.assertFalse(opened)
            def deploy(self, action, request):
                calls.append("app-" + action)
                seat = request.get("primary", "A")
                app.label = source.nodes[seat]["Config"]["Labels"][rebuild.LABEL]
                def engine(ctx, *args, **kwargs):
                    return app.engine("primary" if ctx == seat else ctx, *args, **kwargs)
                result = apps.m.run(action, app.cfg, request, engine)
                self_test.assertTrue(result["verified"])
            def verify(self, *args):
                calls.append("verify")
        self_test = self
        guard_file = host.root / (host.cfg["plan"] + ".json")
        guard_file.write_bytes(guard.encode(authority))
        guard_file.chmod(0o600)
        def evidence(args, challenge, timeout):
            return guard.encode(guard.proof(db, challenge, Cloud))
        control.evidence = evidence

        def command(args, payload=None):
            if payload:
                return guard.encode(guard.run(db, authority, payload, Cloud))
            if args[0] != "/usr/bin/python3":
                return host.command(args, payload)
            flags = dict(zip(args[5::2], args[6::2]))
            op = SimpleNamespace(action=args[4], config=Path(flags["--config"]), recovery=Path(flags["--recovery"]),
                                 manifest_sha256=flags["--manifest-sha256"], attempt=flags["--attempt"], fence=flags["--fence"])
            if args[3] == host.cfg["control"]:
                return site.m.encode(controller.m.control(op, control.cfg, control.pg, control.ssh, control.run_command))
            result = rebuild.execute(op, source.engine, wait=0)
            calls.append(args[4])
            return site.m.encode(result)

        def adapter(cmd, request):
            self.assertEqual(cmd, [str(opts.adapter)])
            return site.m.Site(host.cfg, request, host.root).run()

        with patch.object(site.m, "command", command), patch.object(guard, "CONFIG", host.root):
            self.assertEqual(cutover.execute(opts, adapter)["phase"], "ready")
            self.assertEqual(calls.count("start"), 1)
            opts.action = "commit"
            host.bad["oldRegionDenied"] = False
            with self.assertRaises(ValueError):
                cutover.execute(opts, adapter)
            self.assertEqual(host.include.read_bytes(), site.m.snippet(host.cfg, "closed")[0])
            host.bad.clear()
            self.assertEqual(cutover.execute(opts, adapter)["phase"], "active")
            self.assertEqual(calls.count("start"), 1)
            self.assertEqual(host.include.read_bytes(), site.m.snippet(host.cfg, "target")[0])
            self.assertEqual(calls.count("app-start"), 1)
            guard.monitor(db, Cloud)
            state = site.m.json.loads((host.root/"authority.json").read_bytes())
            run.a.attempt, run.a.fence, run.term = state["attempt"], state["fence"], state["control"]["term"]
            run.a.action = "inspect"
            run.exit_primary()
            self.assertIsNone(site.m.monitor(host.cfg, host.root))
            self.assertEqual(host.include.read_bytes(), site.m.snippet(host.cfg, "closed")[0])
            self.assertEqual(run.promote()["primary"], "C")
            report = site.m.monitor(host.cfg, host.root)
            raw, sig = reporter.sign(report_config, report)
            self.assertEqual(len(sig), 128)
            self.assertEqual(site.m.json.loads(raw)["state"], "degraded")
            self.assertEqual(report["primary"], "C")
            self.assertEqual(report["standbys"], ["B"])
            self.assertEqual(host.include.read_bytes(), site.m.snippet(host.cfg, "target")[0])
            self.assertEqual(calls.count("app-rebind"), 1)
            site.m.monitor(host.cfg, host.root)
            self.assertEqual(calls.count("app-rebind"), 1)
            control.keys.clear()  # The independent authority can no longer establish this term.
            with self.assertRaises(ValueError):
                guard.monitor(db, Cloud)
            self.assertEqual(db.execute("SELECT phase FROM authority").fetchone()[0], "revoked")
            self.assertTrue(all(not row["State"]["Running"] for row in app.rows.values()))
            with self.assertRaises(ValueError):
                site.m.monitor(host.cfg, host.root)
            self.assertEqual(host.include.read_bytes(), site.m.snippet(host.cfg, "closed")[0])


if __name__ == "__main__":
    unittest.main()

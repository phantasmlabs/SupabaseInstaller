"""Real regional receipt, controller and witness. In-memory etcd and Linux process doubles."""
import base64
import importlib.util
from pathlib import Path
import unittest


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


m = load("ha-region-control")


class Control(unittest.TestCase):
    def setUp(self, start=True):
        rig = load("test-ha-rebuild").Rebuild()
        self.addCleanup(rig.doCleanups)
        rig.setUp()
        a = self.a = rig.a
        a.attempt = "a"*32
        self.rig = rig
        if start:
            rig.run_action("start")
        self.cfg = dict(controller="control-01", witness="remote-01", clusterId="456",
                        rebuildConfig=str(a.config), rebuildSHA256=m.digest(a.config.read_bytes()),
                        targetUnits=["supabase-writers.service"])
        self.enrollment = dict(projectId=rig.cfg["projectId"], systemId=rig.cfg["systemId"],
                               manifestSHA256=a.manifest_sha256,
                               **{k: self.cfg[k] for k in ("controller", "witness", "clusterId", "rebuildSHA256")})
        root = a.target.parent
        proof = root/"proof"
        proof.write_bytes(b"proof")
        self.wcfg = dict(clusterId="456", enrollment=self.enrollment, proof=str(proof), proofSHA256=m.digest(b"proof"))
        self.live = self.masked = self.reject = self.replay = False
        self.keys = {}
        self.rev = 0
        self.a.config = root/"control"
        self.a.config.write_bytes(m.encode(self.cfg))
        self.a.config.chmod(0o600)

    def rpc(self, cfg, path, body):
        self.rev += 1
        if path == "lease/grant":
            return {"ID": str(self.rev), "TTL": body["TTL"]}
        self.assertEqual(path, "kv/txn")
        for c in body["compare"]:
            item = self.keys.get(c["key"], {})
            if c["target"] == "VERSION":
                if item:
                    return {}
            elif c["target"] == "CREATE":
                if item.get("create_revision") != c["create_revision"]:
                    return {}
            elif item.get("value") != c["value"]:
                return {}
        result = dict(succeeded=True, responses=[])
        for action in body["success"]:
            kind, req = next(iter(action.items()))
            key = req["key"]
            if kind == "request_put":
                self.keys[key] = dict(req, create_revision=str(self.rev))
            elif kind == "request_delete_range":
                self.keys.pop(key, None)
            else:
                result["responses"].append({"response_range": {"kvs": [self.keys[key]]}})
        return result

    def evidence(self, args, challenge, timeout):
        return m.encode(dict(challenge, exclusive=True, externalFence=True, oldRegionDenied=not self.reject))

    def ssh(self, cfg, req):
        answer = m.witness(self.wcfg, req, self.evidence, self.rpc)
        if self.replay:
            answer["nonce"] = "old"
        return answer

    def run_command(self, argv):
        if argv[0].endswith("systemd-run"):
            self.assertIn("--property=ExecStopPost=/usr/bin/systemctl mask --now supabase-writers.service", argv)
            self.live = True
        elif argv[1] == "list-units":
            return argv[-1].encode() + b" loaded active running" if self.live else b""
        elif argv[1] == "stop":
            self.live = False
        elif argv[1] == "mask":
            self.masked = True
        else:
            self.fail(argv)

    def pg(self, args, cfg):
        shadow = type(args)(**vars(args))
        shadow.config = Path(cfg["rebuildConfig"])
        shadow.action = "inspect"
        return load("ha-rebuild").execute(shadow, self.rig.engine, wait=0)

    def issue(self, action):
        self.a.action = action
        return m.control(self.a, self.cfg, self.pg, self.ssh, self.run_command)

    def test_arm_retry_and_revoke(self):
        result = self.issue("arm")
        self.assertEqual(result["phase"], "armed")
        self.assertEqual(result, self.issue("arm"))
        self.assertEqual(result, self.issue("inspect"))
        self.assertEqual(self.issue("stop")["phase"], "stopped")
        self.assertFalse(self.live)
        self.assertEqual(self.issue("stop")["term"], result["term"])
        with self.assertRaises(ValueError):
            self.issue("arm")

    def test_stop_before_arm_is_final(self):
        self.assertEqual(self.issue("stop")["phase"], "stopped")
        with self.assertRaises(ValueError):
            self.issue("arm")

    def test_expired_lease_blocks_restart(self):
        self.issue("arm")
        self.keys = {k:v for k,v in self.keys.items() if not base64.b64decode(k).endswith(b"/live")}
        for action in ("inspect", "arm"):
            with self.assertRaises(ValueError):
                self.issue(action)

    def test_withdrawn_proof_blocks_and_masks(self):
        self.a.term = self.issue("arm")["term"]
        self.reject = True
        with self.assertRaises(ValueError):
            self.issue("watch")
        self.assertTrue(self.masked)

    def test_lag_and_wrong_witness(self):
        self.rig.lag = True
        with self.assertRaises(ValueError):
            self.issue("arm")
        self.assertFalse(self.keys)
        self.rig.lag = False
        self.enrollment["systemId"] = "999"
        with self.assertRaises(ValueError):
            self.issue("arm")
        self.assertFalse(self.keys)

    def test_remote_read_only_guard(self):
        key = Path(self.wcfg.pop("proof"))
        self.wcfg.pop("proofSHA256")
        key.chmod(0o600)
        self.wcfg["proofSSH"] = dict(ssh="guard@aws.example.org", sshKey=str(key), knownHosts=str(key))
        verify = self.evidence

        def forced_command(command, req, timeout):
            self.assertEqual(command[0], "/usr/bin/ssh")
            self.assertIn("-oStrictHostKeyChecking=yes", command)
            self.assertTrue(command[-1].endswith("ha-guard.py --proof"))
            self.assertEqual(timeout, 45)
            return verify(command, req, timeout)

        self.evidence = forced_command
        self.assertEqual(self.issue("arm")["phase"], "armed")

    def test_nonce_and_daemon(self):
        self.issue("arm")
        self.replay = True
        with self.assertRaises(ValueError):
            self.issue("inspect")
        self.replay = False
        self.live = False
        with self.assertRaises(ValueError):
            self.issue("inspect")


if __name__ == "__main__":
    unittest.main()

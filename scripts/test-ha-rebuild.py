"""Exercise topology lifecycle with a real region restore and in-memory Docker engines."""
import importlib.util
import json
from pathlib import Path
import subprocess
import unittest


def module(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


m = module("ha-rebuild")


class ControlLimits(unittest.TestCase):
    def test_pg17_labels_and_missing_or_ambiguous_values(self):
        control = """max_connections setting: 64
max_worker_processes setting: 8
max_wal_senders setting: 10
max_prepared_xacts setting: 0
max_locks_per_xact setting: 96"""
        for script in (m.BOOT, module("ha-region-archive").REPLAY):
            loop = script[script.index("for k in max_connections"):]
            loop = loop[:loop.index("\ndone")+5]
            loop = loop.replace('echo "$k=$n" >>trial.conf', 'limits+=(-c "$k=$n")')
            def run(data):
                return subprocess.run(["bash","-euc", 'pg_controldata() { echo "$CONTROL"; }\n'
                    + loop + '\necho "${limits[*]}"'], env={"CONTROL":data,"PATH":"/usr/bin:/bin"},
                    stdout=subprocess.PIPE, text=True)
            result = run(control)
            self.assertEqual(result.returncode,0)
            self.assertIn("max_prepared_transactions=0 -c max_locks_per_transaction=96",result.stdout)
            for bad in [control.splitlines()[0], control.replace("96","x"), control+"\n"+control]:
                self.assertNotEqual(run(bad).returncode,0)


class Rebuild(unittest.TestCase):
    def setUp(self):
        fixture = module("test-ha-region-cluster")
        case = fixture.TestRegion()
        self.addCleanup(case.doCleanups)
        case.setUp()
        a = case.a
        receipt = fixture.m.restore(a, case.cfg)
        self.a = a
        a.recovery, a.action, a.attempt, a.fence = a.target, "start", "test", "epoch1"
        root = a.target.parent
        a.config = root / "plan.json"
        credentials = root / "credentials"
        credentials.mkdir(mode=0o700)
        for filename in ["pgsodium_root.key", "ca.crt", "pgpass", *[s + ext for s in "ABC" for ext in (".crt", ".key")]]:
            f = credentials / filename
            f.write_bytes(b"a"*64 if filename == "pgsodium_root.key" else b"secret-repl-material")
            f.chmod(0o600)
        self.cfg = dict(projectId="project", systemId="123", destination=receipt["destination"],
                        credentials=str(credentials), manifest=str(a.bundle/"manifest.json"), prefix="pg-recovered",
                        image="sha256:" + "e"*64, network="a"*25, contexts={s: s for s in "ABC"},
                        pgsodiumSHA256=m.region.digest(credentials/"pgsodium_root.key"))
        a.config.write_text(json.dumps(self.cfg))
        self.nodes, self.actions = {}, []
        self.lag = self.open = False

    def engine(self, seat, *cmd, stage=None):
        self.assertNotIn("secret-repl-material", str(cmd))
        self.actions.append((seat, cmd[0]))
        cid = seat.lower()*64
        if cmd[0] == "network":
            return json.dumps([dict(Id=self.cfg["network"], Driver="overlay", Internal=not self.open,
                                    Attachable=True, Options={"encrypted": ""})])
        if cmd[0] == "image":
            return self.cfg["image"]
        if cmd[:2] == ("container", "ls"):
            return cid if seat in self.nodes else ""
        if cmd[:2] == ("container", "inspect"):
            return json.dumps([self.nodes[seat]])
        if cmd[0] == "run":
            self.assertNotIn(seat, self.nodes)
            self.assertIn("--pull=never", cmd)
            self.assertIn("primary_conninfo=", m.BOOT)
            self.nodes[seat] = dict(Name="/"+cmd[cmd.index("--name")+1], Image=self.cfg["image"],
                                    Config=dict(Labels=dict([cmd[cmd.index("--label")+1].split("=")])),
                                    HostConfig=dict(NetworkMode=self.cfg["network"], PortBindings={}),
                                    NetworkSettings=dict(Networks=dict(private=dict(NetworkID=self.cfg["network"]))),
                                    State=dict(Running=True))
            return cid
        if cmd[0] == "cp":
            files, directory = stage
            self.assertEqual(files["key"], b"a"*64)
            self.assertEqual("pgpass" in files, seat != "A")
            self.assertEqual(directory, self.a.recovery / "pgdata" if seat == "A" else None)
            return ""
        if cmd[0] == "exec":
            if "sha256sum" in cmd:
                return self.cfg["pgsodiumSHA256"]
            if "touch" in cmd:
                return ""
            if seat == "A":
                return "123|f|0/10|rebuild_B,rebuild_C"
            return "123|t|f|streaming" if self.lag else "123|t|t|streaming"
        if cmd[0] == "stop":
            self.nodes[seat]["State"]["Running"] = False
            return ""
        self.fail(cmd)

    def run_action(self, action):
        self.a.action = action
        return m.execute(self.a, self.engine, wait=0)

    def test_lifecycle(self):
        subprocess.run(["bash", "-n"], check=True, input=m.BOOT.encode())
        self.assertEqual(self.run_action("start")["phase"], "running")
        self.assertEqual(self.run_action("start")["standbys"], ["B", "C"])
        self.assertEqual(self.run_action("inspect")["replayBoundary"], "0/10")
        self.assertEqual([s for s, a in self.actions if a=="run"], list("ABC"))
        self.assertEqual(self.run_action("stop")["phase"], "stopped")
        self.assertEqual([s for s, a in self.actions if a=="stop"], list("CBA"))
        with self.assertRaises(ValueError):
            self.run_action("start")

    def test_copy_tamper(self):
        (self.a.target / "pgdata"/"empty").write_bytes(b"x")
        with self.assertRaises(ValueError):
            self.run_action("start")
        self.assertFalse(self.actions)

    def test_decline_nonisolated_network(self):
        self.open = True
        with self.assertRaises(ValueError):
            self.run_action("start")
        self.assertFalse(self.nodes)

    def test_missing_member_or_lag(self):
        self.run_action("start")
        self.lag = True
        with self.assertRaises(ValueError):
            self.run_action("inspect")
        self.nodes.pop("C")
        with self.assertRaises(ValueError):
            self.run_action("start")
        self.assertNotIn("C", self.nodes)

    def test_attempt_or_container_changed(self):
        self.run_action("start")
        self.a.fence = "epoch2"
        with self.assertRaises(ValueError):
            self.run_action("inspect")
        self.a.fence = "epoch1"
        self.nodes["C"]["HostConfig"]["PortBindings"] = {"5432/tcp": []}
        with self.assertRaises(ValueError):
            self.run_action("inspect")


if __name__ == "__main__":
    unittest.main()

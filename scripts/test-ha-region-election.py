"""Use the real witness, persisted regional receipts and a simulated Docker/PG cluster."""
import importlib.util
import json
from pathlib import Path
import unittest
from unittest.mock import patch


def load(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


control = load("test-ha-region-control")
rebuild = load("ha-rebuild")


class Election(unittest.TestCase):
    def setUp(self, start=True):
        case = self.case = control.Control()
        self.addCleanup(case.doCleanups)
        case.setUp(start=False)
        self.rig = case.rig
        self.rig.cfg["autoFailover"] = True
        config = Path(case.cfg["rebuildConfig"])
        config.write_text(json.dumps(self.rig.cfg))
        case.cfg["rebuildSHA256"] = case.enrollment["rebuildSHA256"] = control.m.digest(config.read_bytes())
        case.a.config.write_bytes(control.m.encode(case.cfg))
        self.real = self.rig.engine
        self.rig.engine = self.docker
        self.positions = dict(B="0/20", C="0/30")
        self.promoted, self.following, self.term = [], None, None
        self.a = type(case.a)(**vars(case.a))
        self.a.config = config
        if not start:
            return
        self.a.action = "start"
        rebuild.execute(self.a, self.docker, wait=0)
        self.a.action = "inspect"
        self.term = self.case.issue("arm")["term"]
        self.case.a.term = self.term
        self.exit_primary()

    def exit_primary(self):
        old = self.rig.nodes["A"]
        old.update(RestartCount=0, State=dict(Running=False, Restarting=False, Pid=0, Status="exited"))
        old["HostConfig"]["RestartPolicy"] = dict(Name="no")

    def docker(self, seat, *cmd, stage=None):
        if cmd[0] == "run":
            cid = self.real(seat, *cmd, stage=stage)
            obj = self.rig.nodes[seat]
            obj["Id"] = cid
            obj["Config"].update(Entrypoint=["/bin/bash"], Cmd=list(cmd[cmd.index("-c"):]))
            return cid
        if cmd[0] == "exec":
            query = cmd[-1]
            if "synchronous_commit" in query:
                followers = "rebuild_B,rebuild_C" if seat == "A" else "rebuild_" + self.following
                return "123|f|1|0/40|remote_apply|" + followers
            if "pg_last_wal_receive_lsn" in query:
                return f"123|t|1|{self.positions[seat]}|{self.positions[seat]}|f|t"
            if query == "SELECT pg_is_in_recovery()":
                return "f" if seat in self.promoted else "t"
            if "pg_promote(" in query:
                self.assertFalse(self.promoted)
                self.promoted.append(seat)
                return "t"
            if "follow" in cmd:
                self.assertIn("host=pg-recovered-" + self.promoted[0].lower(), query)
                self.following = seat
                return ""
            if query == "SELECT pg_reload_conf()":
                return "t"
            if "sender_host" in query:
                return "123|t|t|streaming|pg-recovered-" + self.promoted[0].lower()
        return self.real(seat, *cmd, stage=stage)

    def elect(self, candidate):
        req = dict(identity=dict(self.case.enrollment, attempt=self.a.attempt, fence=self.a.fence),
                   op="elect", primary=candidate, term=self.term, nonce="a"*32)
        return self.case.ssh(self.case.cfg, req)["writerEpoch"]

    def promote(self):
        return rebuild.execute(self.a, self.docker, wait=0, authorize=self.elect)

    def test_controller_elects_highest_replayed_standby(self):
        self.assertEqual(self.case.issue("inspect")["phase"], "electing")
        self.assertFalse(self.promoted)
        class EndRound(Exception):
            pass
        original = control.m.reconcile
        def roundtrip(a, cfg, authorize):
            return original(a, cfg, authorize, self.docker)
        with patch.object(control.m, "reconcile", roundtrip), patch.object(control.m.time, "sleep", side_effect=EndRound):
            self.case.a.action = "watch"
            with self.assertRaises(EndRound):
                control.m.control(self.case.a, self.case.cfg, contact=self.case.ssh, invoke=self.case.run_command)
        self.assertEqual(self.promoted, ["C"])
        self.assertEqual(self.following, "B")
        current = self.case.issue("inspect")
        self.assertEqual(current["primary"], "C")
        self.assertEqual(current["standbys"], ["B"])
        self.assertEqual(current["fenced"], ["A"])
        self.assertGreater(int(current["writerEpoch"]), int(self.term))
        self.assertEqual(self.promote()["writerEpoch"], current["writerEpoch"])
        self.assertEqual(self.promoted, ["C"])
        with self.assertRaises(ValueError):
            self.elect("B")

    def test_tie_is_stable_and_restarted_writer_blocks_readiness(self):
        self.positions["B"] = "0/30"
        self.assertEqual(self.promote()["primary"], "B")
        self.rig.nodes["A"]["State"]["Running"] = True
        with self.assertRaises(ValueError):
            self.promote()

    def test_no_promotion_with_unsafe_restart_or_stale_replay(self):
        old = self.rig.nodes["A"]
        old["HostConfig"]["RestartPolicy"]["Name"] = "always"
        with self.assertRaises(ValueError):
            self.promote()
        old["HostConfig"]["RestartPolicy"]["Name"] = "no"
        self.positions["B"] = "0/01"
        with self.assertRaises(ValueError):
            self.promote()
        self.assertFalse(self.promoted)

    def test_lost_authority_and_mismatched_term(self):
        prior = self.term
        self.term = "999"
        with self.assertRaises(ValueError):
            self.elect("B")
        self.term = prior
        self.case.reject = True
        with self.assertRaises(ValueError):
            self.promote()
        self.assertFalse(self.promoted)
        self.case.reject = False
        self.case.keys.clear()
        with self.assertRaises(ValueError):
            self.promote()
        self.assertFalse(self.promoted)


if __name__ == "__main__":
    unittest.main()

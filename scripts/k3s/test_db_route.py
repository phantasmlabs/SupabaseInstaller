import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import db_route as r


class RouteTest(unittest.TestCase):
    def setUp(self):
        self.writer = dict(system_id="123456", replica=False, lsn="1/10", capacity=97,
                           timeline="0000000A", streaming=["db-b", "db-c"])
        self.replica = dict(system_id="123456", replica=True, lsn="0/FFFFFFFF", capacity=97,
                            receiver=dict(source="db-a", tli=10), paused=False)
        self.samples = {"db-a": self.writer, "db-b": self.replica, "db-c": dict(self.replica)}
        self.args = (self.run_sql, "db-a", ["db-b", "db-c"], 17, "123456")

    def run_sql(self, node, *args):
        self.assertEqual(args[0], "psql")
        return json.dumps(self.samples[node])

    def test_lag_isolation_and_reentry_across_wal_boundary(self):
        plan, limits = r._plan(*self.args)
        self.assertEqual(plan["lag_bytes"], {"db-b": 17, "db-c": 17})
        self.assertEqual(plan["readers"], ["db-b", "db-c"])
        self.assertEqual(limits, {"db-a": 48, "db-b": 48, "db-c": 48})
        self.replica["lsn"] = "0/FFFFFFFE"
        plan, limits = r._plan(*self.args)
        self.assertEqual(plan["readers"], ["db-c"])
        self.assertNotIn("db-b", limits)
        self.replica["lsn"] = "1/10"
        self.assertEqual(r._plan(*self.args)[0]["readers"], ["db-b", "db-c"])

    def test_disconnected_and_paused_fallback_shares_primary_budget(self):
        del self.samples["db-c"]
        self.replica["paused"] = True
        plan, limits = r._plan(*self.args)
        self.assertEqual(plan["excluded"], {"db-c": "unavailable", "db-b": "replay paused"})
        self.assertTrue(plan["fallback"])
        slots, caps = r._allocate(dict.fromkeys(r._SLOTS), plan, limits, {"db-a": "10.0.0.1"})
        self.assertEqual(slots["write_pool/w"], slots["read_pool/r1"])
        self.assertEqual(caps, {"write_pool/w": 24, "read_pool/r1": 24})

    def test_wal_alone_does_not_prove_eligibility(self):
        for field, val in (("receiver", None), ("receiver", dict(source="db-a", tli=9)),
                           ("receiver", dict(source="db-x", tli=10)), ("system_id", "789"),
                           ("lsn", "1/11"), ("lsn", None), ("capacity", 1)):
            with self.subTest(field=field, val=val), patch.dict(self.replica, {field: val}):
                self.assertEqual(r._plan(*self.args)[0]["readers"], ["db-c"])
        self.writer["streaming"].append("db-b")
        self.assertEqual(r._plan(*self.args)[0]["readers"], ["db-c"])

    @patch.object(r, "disable")
    def test_split_brain_or_unexpected_writer_closes_routes(self, disable):
        for row, key, val in ((self.writer, "replica", True), (self.writer, "system_id", "88"),
                              (self.replica, "replica", False)):
            with patch.dict(row, {key: val}), self.assertRaises(ValueError):
                r.reconcile(*self.args[:3], "conf", "proxy", system_id="123456")
            disable.assert_called_once_with("conf", "proxy")
            disable.reset_mock()

    def test_names_and_limits_checked_before_any_probe(self):
        for target, lag in (("db-a", 0), ("db-a\nserver x", 0), ("db-b", -1), ("db-b", True)):
            with self.assertRaises(ValueError):
                r._plan(None, "db-a", [target], lag, None)

    def test_malformed_config_not_adopted(self):
        with tempfile.TemporaryDirectory() as d:
            path = Path(d) / "haproxy.cfg"
            path.write_text("user-managed")
            with self.assertRaises(ValueError):
                r.initialize(d)
            self.assertEqual(path.read_text(), "user-managed")

    def test_expansion_preserves_existing_reader_slot(self):
        plan, limits = r._plan(*self.args)
        ips = {"db-a": "10.0.0.1", "db-b": "10.0.0.2", "db-c": "10.0.0.3"}
        current = {"write_pool/w": ips["db-a"], "read_pool/r1": ips["db-c"], "read_pool/r2": None}
        expanded, _ = r._allocate(current, plan, limits, ips)
        self.assertEqual(expanded, dict(current, **{"read_pool/r2": ips["db-b"]}))

    @patch.object(r, "_docker", return_value=r._CONFIG)
    @patch.object(r, "_addresses", return_value={"db-a": "10.0.0.1", "db-b": "10.0.0.2"})
    @patch.object(r, "_states")
    @patch.object(r, "_cli", return_value="")
    def test_only_stale_sessions_terminated(self, cli, states, addresses, docker):
        self.samples["db-c"]["paused"] = True
        current = {"write_pool/w": "10.0.0.1", "read_pool/r2": "10.0.0.2", "read_pool/r1": "10.0.0.3"}
        states.side_effect = [current, dict(current, **{"read_pool/r1": None})]
        with tempfile.TemporaryDirectory() as d:
            r.initialize(d)
            r.reconcile(*self.args[:3], d, "proxy")
        self.assertEqual(cli.call_args_list[0].args[1],
                         ["set server read_pool/r1 state maint", "shutdown sessions server read_pool/r1"])
        self.assertTrue(all(command.startswith("set maxconn server ") for command in cli.call_args.args[1]))

    @patch.object(r, "_docker")
    def test_network_identity(self, docker):
        docker.return_value = "\n".join(json.dumps({"pool": dict(NetworkID=net, IPAddress=ip)})
                                       for net, ip in (("x", "10.0.0.1"), ("y", "10.0.0.2")))
        with self.assertRaisesRegex(ValueError, "foreign network"):
            r._addresses("proxy", ["db-a"])

    @patch.object(r, "_cli")
    def test_runtime_state_validation(self, cli):
        cli.return_value = """1
# be_name srv_name srv_addr srv_port srv_admin_state
write_pool w 10.0.0.1 5432 4
read_pool r1 10.0.0.2 5432 4
read_pool r2 10.0.0.3 5432 5
"""
        self.assertEqual(r._states("proxy"),
                         {"write_pool/w": "10.0.0.1", "read_pool/r1": "10.0.0.2", "read_pool/r2": None})
        cli.return_value = cli.return_value.replace("r2", "r1")
        with self.assertRaisesRegex(ValueError, "unexpected HAProxy slots"):
            r._states("proxy")

    @patch.object(r, "_docker", return_value=r._CONFIG)
    @patch.object(r, "_addresses", return_value={"db-a": "10.0.0.1", "db-b": "10.0.0.2", "db-c": "10.0.0.3"})
    @patch.object(r, "_states")
    @patch.object(r, "_cli", return_value="")
    def test_reentry_does_not_set_same_ip(self, cli, states, addresses, docker):
        active = {"write_pool/w": "10.0.0.1", "read_pool/r1": "10.0.0.2", "read_pool/r2": "10.0.0.3"}

        def sample(proxy, assigned=None):
            if assigned is not None:
                assigned.update(active)
                return dict(active, **{"read_pool/r2": None})
            return active

        states.side_effect = sample
        with tempfile.TemporaryDirectory() as d:
            r.initialize(d)
            r.reconcile(*self.args[:3], d, "proxy")
        commands = cli.call_args.args[1]
        self.assertIn("set server read_pool/r2 state ready", commands)
        self.assertFalse(any(" addr " in command for command in commands))

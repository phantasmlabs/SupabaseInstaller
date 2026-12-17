"""Offline checks for the fixed three-seat staged database exercise."""
import copy
import hashlib
import json
from pathlib import Path
import shlex
import sys
import unittest
from unittest.mock import Mock, patch

LAB = Path(__file__).resolve().parents[2] / "scripts/ha-lab"
sys.path.insert(0, str(LAB))
from fixture import DB, DCS, Docker, ENVOY, Failure, NODES, VOLUME_OWNER, WRITERS
from scenarios import CUSTOM, Lab, PGDATA, staged_bootstrap, topology


SCOPE = "sbi-ha-" + "12" * 16
SYSTEM = "1777777711111"


class SimulatedLab(Lab):
    """Keep startup, member configuration and all role decisions in real lab code."""

    def lock(self):
        return NODES[0]

    def majority(self, required=2):
        return True

    def api(self, node, path):
        if path == "config":
            return json.dumps(self.manifest["members"][0]["patroni"]["bootstrap"]["dcs"])
        return "{}"

    def query(self, route, statement, optional=False):
        if "inet_server_addr()" in statement:
            return "10.1.2.3"
        if "INSERT INTO" in statement and route == WRITERS[len(self.writes)]:
            if self.writes and self.d.state("pg-c") != "exited":
                raise AssertionError("standby still online for second write")
            return str(len(self.writes) + 1)
        if route in WRITERS and "bool_and" in statement:
            return "t"
        raise AssertionError("unexpected routed query")

    def sql(self, node, statement, optional=False):
        if "transaction_read_only" in statement:
            return SYSTEM + ("|f|off" if node == NODES[0] else "|t|on")
        if "system_identifier" in statement:
            return SYSTEM
        if "inet_server_addr()" in statement:
            return "127.0.0.1"
        if "sync_state='sync'" in statement:
            return NODES[1]
        if "SELECT r.sync_state" in statement:
            return "potential"
        if "count(DISTINCT r.application_name)" in statement:
            return "1" if self.d.state("pg-c") == "exited" else "2"
        if "SHOW max_connections" in statement:
            return "64"
        if "pg_create_logical_replication_slot" in statement:
            return ""
        if "bool_and" in statement:
            self.d.replica_reads.append((node, len(self.writes)))
            return "t"
        if node != "seed":
            raise AssertionError("unexpected member query")
        if "DO $migration$" in statement:
            self.d.claims_installed = True
        if "SELECT coalesce(auth.uid()" in statement:
            return "t" if self.d.claims_installed and self.d.claims_supported else "f"
        return "1"


def simulated_docker(scope=SCOPE):
    d = Docker(scope)
    d.replica_reads = []
    d.claims_installed = False
    d.claims_supported = True
    d.stopped = set()
    d.verify = Mock()
    d.create = Mock(wraps=d.create)

    def command(*args, **kwargs):
        if args[:2] == ("network", "create"):
            return "a" * 64
        if args[:2] == ("network", "inspect"):
            return "true " + scope
        if args[:2] == ("volume", "inspect"):
            return scope + " " + d.volume_owner if "--format" in args else None
        if args[:2] == ("volume", "create"):
            if VOLUME_OWNER + "=" + d.volume_owner not in args:
                raise AssertionError("missing per-run ownership")
            return args[-1]
        if args[0] == "create":
            return str(d.create.call_count).zfill(64)
        if args[0] in ("start", "stop"):
            if args[0] == "stop":
                d.stopped.add(args[-1])
            else:
                d.stopped.discard(args[-1])
            return "ok"
        if args[0] == "cp" or args[:2] in (("container", "rm"), ("volume", "rm"), ("network", "rm")):
            return "ok"
        if args[0] == "wait":
            return "0"
        if args[0] == "inspect":
            if args[2] == "{{.State.Status}}":
                return "exited" if args[-1] in d.stopped else "running"
            if args[2] == "{{json .Mounts}}":
                return json.dumps([{"Destination": path, "Name": scope + "-" + role, "RW": True, "Type": "volume"}
                                   for path, role in ((PGDATA, "data-c"), (CUSTOM, "config-c"))])
            return "10.1.2.3"
        raise AssertionError("unexpected Docker request")

    d.command = Mock(side_effect=command)
    return d


def immediate(label, condition, **kwargs):
    value = condition()
    if not value:
        raise Failure("timeout waiting for " + label)
    return value


class StagedLab(unittest.TestCase):
    def setUp(self):
        self.d = simulated_docker()
        self.preview = topology(SCOPE, "strict_sync")
        for replacement in (patch("scenarios.Lab", SimulatedLab), patch("scenarios.wait", immediate),
                            patch("scenarios.sys.stderr")):
            replacement.start()
            self.addCleanup(replacement.stop)

    def test_claims_must_work_before_clone_or_gotrue(self):
        self.d.claims_supported = False
        with self.assertRaisesRegex(Failure, "seed did not recognize PostgREST JWT claims"):
            staged_bootstrap(self.d, {}, {}, self.preview)
        self.assertTrue(self.d.claims_installed)

    def test_scope_identity_and_fresh_context(self):
        for bad in ("sbi-ha-" + "f" * 31, "sbi-ha-" + "A" * 32, "sbi-ha-" + "a" * 33):
            with self.assertRaises(Failure):
                Docker(bad)
        for scope in ("sbi-ha-" + "0" * 24, "sbi-ha-" + "0" * 32):
            with self.assertRaises(Failure):
                staged_bootstrap(self.d, {}, {}, topology(scope, "strict_sync"))
        with self.assertRaises(Failure):
            staged_bootstrap(self.d, {}, {}, self.preview, fail_after="member")
        self.d.net = "f" * 64
        with self.assertRaises(Failure):
            staged_bootstrap(self.d, {}, {}, self.preview)
        self.d.command.assert_not_called()
        self.d.verify.assert_not_called()

    def test_untrusted_edits_fail_before_engine_access(self):
        for path, value in [
            (("replication",), "async"),
            (("members",), self.preview["members"][:2]),
            (("members", 0, "initialization"), "restore"),
            (("members", 1, "nodeId"), "local"),
            (("members", 1, "writerPort"), 8080),
            (("members", 2, "writerPort"), 5432),
            (("members", 1, "dataVolume"), SCOPE + "-data-a"),
            (("members", 1, "etcdVolume"), "/var/lib/foreign"),
            (("members", 2, "configVolume"), "foreign"),
            (("members", 0, "etcdArgs", 5), "wrong-token"),
            (("members", 0, "etcdArgs", 2), "untrusted-command"),
            (("members", 1, "patroni", "bootstrap", "dcs", "synchronous_mode_strict"), 1),
            (("members", 1, "patroni", "postgresql", "parameters", "max_connections"), 64.0),
            (("members", 2, "patroni", "postgresql", "parameters", "archive_command"), "untrusted-command"),
            (("members", 2, "patroni", "postgresql", "authentication"), {"password": "secret-value"}),
            (("writer", "static_resources", "clusters", 0, "type"), "STATIC"),
            (("other",), float("nan")),
        ]:
            with self.subTest(path=path):
                # Mutating the return value must not poison the cached reference.
                preview = topology(SCOPE, "strict_sync")
                parent = preview
                for key in path[:-1]:
                    parent = parent[key]
                parent[path[-1]] = value
                with self.assertRaises(Failure) as caught:
                    staged_bootstrap(self.d, {}, {}, preview)
                self.assertNotRegex(str(caught.exception), "secret-value|untrusted-command")
        self.d.command.assert_not_called()
        self.d.verify.assert_not_called()

    def test_cannot_adopt_old_volumes_even_with_identical_scope(self):
        d = self.d
        name = SCOPE + "-config-b"
        d.command.side_effect = ["existing"]
        with self.assertRaisesRegex(Failure, "refuse to reuse"):
            d.volume("config-b")
        self.assertEqual(d.volumes, [])
        # create can race another run, or the first inspect might have failed.
        other = Docker(SCOPE)
        d.command.side_effect = [None, name, SCOPE + " " + other.volume_owner]
        with self.assertRaisesRegex(Failure, "ownership mismatch"):
            d.volume("config-b")
        self.assertEqual(d.volumes, [])
        d.command.reset_mock()
        d.cleanup()
        d.command.assert_not_called()

    def test_after_seed_failure_has_identity_and_never_starts_patroni(self):
        with self.assertRaisesRegex(Failure, "^injected after seed$") as caught:
            staged_bootstrap(self.d, {}, {}, self.preview, fail_after="seed")
        self.assertEqual(caught.exception.seed_system_id, SYSTEM)
        self.assertEqual(set(self.d.containers), {"probe", *DCS})
        self.assertEqual(len(self.d.volumes), 5)
        self.assertEqual(self.d.create.call_args.args[0], "seed")
        self.assertTrue(self.d.create.call_args.kwargs["offline"])

    def test_legacy_start_reclone_and_standalone_copy_use_owned_disks(self):
        for policy in ("async", "strict_sync"):
            with self.subTest(policy=policy):
                scope = "sbi-ha-" + "e" * 24
                d = simulated_docker(scope)
                lab = SimulatedLab(d, {}, {}, policy)
                lab.signup = Mock()
                lab.start()
                lab.signup.assert_called_once()
                original = topology(scope, policy)
                self.assertEqual(lab.report["configSHA256"],
                                 hashlib.sha256(json.dumps(original, sort_keys=True).encode()).hexdigest())
                expected = {m[k] for m in original["members"] for k in ("etcdVolume", "dataVolume", "configVolume")}
                self.assertEqual(set(d.volumes), expected)
                old_data, old_config = lab.data["pg-b"], lab.custom["pg-b"]
                d.discard("pg-b")
                lab.member("pg-b", source="pg-a", replacement=True)
                self.assertTrue(lab.data["pg-b"].startswith(old_data + "-replacement-"))
                self.assertTrue(lab.custom["pg-b"].startswith(old_config + "-replacement-"))
                self.assertTrue(expected.issubset(d.volumes))
                lab.data["standalone"] = d.volume("data-standalone")
                lab.custom["standalone"] = d.volume("custom-standalone")
                lab.copy_config("pg-b", "standalone")
                d.cleanup()
                removed = [c.args[-1] for c in d.command.call_args_list if c.args[:2] == ("volume", "rm")]
                self.assertEqual(removed, d.volumes)
                self.assertEqual(len(set(removed)), 13)

    def test_verified_bootstrap_uses_rendered_volumes_configs_and_routes(self):
        original = copy.deepcopy(self.preview)
        report = staged_bootstrap(self.d, {}, {}, self.preview)
        self.assertEqual(self.preview, original)
        self.assertEqual(report["configSHA256"], hashlib.sha256(json.dumps(original, sort_keys=True).encode()).hexdigest())
        self.assertEqual(report["systemID"], SYSTEM)
        self.assertIs(report["sameSystemID"], True)
        self.assertEqual(report["independentVolumes"], 9)
        self.assertEqual(report["confirmedRows"], 2)
        self.assertEqual(report["restartedReplica"], NODES[2])
        self.assertIs(report["sameVolumesAfterRestart"], True)
        self.assertIs(report["strictSyncAfterRestart"], True)
        self.assertEqual(report["writer"], NODES[0])
        self.assertEqual(report["replicas"], list(NODES[1:]))
        self.assertEqual(report["routes"], list(WRITERS))
        self.assertEqual(report["synchronousStandby"], NODES[1])
        self.assertEqual([w["path"] for w in report["writes"]], list(WRITERS))
        self.assertEqual(self.d.replica_reads, [("pg-b", 1), ("pg-c", 1), ("pg-b", 2), ("pg-b", 2), ("pg-c", 2)])
        replica = self.d.containers["pg-c"]
        actions = [c.args[0] for c in self.d.command.call_args_list
                   if c.args[0] in ("start", "stop") and c.args[1] == replica]
        self.assertEqual(actions, ["start", "stop", "start"])
        self.assertEqual(set(report["images"]), {DB, ENVOY})
        self.assertEqual(set(self.d.containers), {"probe", *DCS, *NODES, *WRITERS})
        calls = {c.args[0]: c for c in self.d.create.call_args_list}
        for i, m in enumerate(original["members"]):
            etcd = calls[DCS[i]]
            self.assertIn("etcd " + shlex.join(m["etcdArgs"]), etcd.args[1])
            self.assertEqual(etcd.args[3], [(m["etcdVolume"], "/dcs", False)])
            pg = calls[NODES[i]]
            self.assertEqual(pg.args[3], [(m["dataVolume"], PGDATA, False), (m["configVolume"], CUSTOM, False)])
            cfg = json.loads(pg.args[2]["opt/lab/patroni.json"])
            password = cfg["restapi"].pop("authentication")["password"]
            cfg["postgresql"].pop("authentication")
            self.assertEqual(cfg, m["patroni"])
            self.assertNotIn(password, json.dumps(report))
        for name in WRITERS:
            self.assertEqual(json.loads(calls[name].args[2]["tmp/proxy.json"]), original["writer"])
        self.assertNotRegex(json.dumps(report), r"(?i)password|jwt_secret|bearer |postgres://|owner_id")
        self.assertNotIn(calls["seed"].args[4]["JWT_SECRET"], json.dumps(report))

    def test_inconsistent_system_identity_is_not_success(self):
        sql = SimulatedLab.sql

        def mismatch(lab, node, statement, optional=False):
            if node == NODES[2] and "transaction_read_only" in statement:
                return "111|t|on"
            return sql(lab, node, statement, optional)

        with patch.object(SimulatedLab, "sql", mismatch), self.assertRaisesRegex(Failure, "identity changed"):
            staged_bootstrap(self.d, {}, {}, self.preview)

    def test_missing_replica_row_fails_after_acknowledgement(self):
        sql = SimulatedLab.sql

        def missing(lab, node, statement, optional=False):
            if node == NODES[2] and "bool_and" in statement:
                return "f"
            return sql(lab, node, statement, optional)

        with patch.object(SimulatedLab, "sql", missing), self.assertRaisesRegex(Failure, "acknowledged row"):
            staged_bootstrap(self.d, {}, {}, self.preview)

    def test_refuses_to_stop_a_newly_synchronous_replica(self):
        sql = SimulatedLab.sql

        def switched(lab, node, statement, optional=False):
            if "SELECT r.sync_state" in statement:
                return "sync"
            return sql(lab, node, statement, optional)

        with patch.object(SimulatedLab, "sql", switched), self.assertRaisesRegex(Failure, "not eligible"):
            staged_bootstrap(self.d, {}, {}, self.preview)
        self.assertFalse(any(c.args == ("stop", self.d.containers["pg-c"])
                             for c in self.d.command.call_args_list))

    def test_restart_rejects_changed_actual_config_mount(self):
        command = self.d.command.side_effect
        seen = 0

        def changed(*args, **kwargs):
            nonlocal seen
            result = command(*args, **kwargs)
            if args[:3] == ("inspect", "--format", "{{json .Mounts}}"):
                seen += 1
                if seen == 3:
                    return result.replace("-config-c", "-config-a")
            return result

        self.d.command.side_effect = changed
        with self.assertRaisesRegex(Failure, "volumes changed"):
            staged_bootstrap(self.d, {}, {}, self.preview)

    def test_restarted_replica_must_catch_up_the_second_row(self):
        sql = SimulatedLab.sql

        def delayed(lab, node, statement, optional=False):
            if node == NODES[2] and "bool_and" in statement and len(lab.writes) == 2:
                self.assertIn("='1,2'", statement)
                return "f"
            return sql(lab, node, statement, optional)

        with patch.object(SimulatedLab, "sql", delayed), self.assertRaisesRegex(Failure, "both acknowledged rows"):
            staged_bootstrap(self.d, {}, {}, self.preview)

    def test_strict_mode_must_survive_restart(self):
        api = SimulatedLab.api

        def degraded(lab, node, path):
            if path == "config" and len(lab.writes) == 2:
                return '{"synchronous_mode_strict":false}'
            return api(lab, node, path)

        with patch.object(SimulatedLab, "api", degraded), self.assertRaisesRegex(Failure, "strict synchronous"):
            staged_bootstrap(self.d, {}, {}, self.preview)


if __name__ == "__main__":
    unittest.main()

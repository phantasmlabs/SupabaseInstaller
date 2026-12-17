"""Fast, offline checks for the isolation and decision rules of the Docker HA lab."""
import hashlib
import io
import json
from pathlib import Path
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import Mock, patch

LAB = Path(__file__).resolve().parents[2] / "scripts/ha-lab"
sys.path.insert(0, str(LAB))
from fixture import Docker, Failure, IMAGES, LABEL, NODES, URL, archive, check_local_engine, dependencies, seed_files
from scenarios import Lab, TTL, config, topology
from faults import crash, isolated_role, network_partition, refresh_stale_slot
from standalone import standalone


class Isolation(unittest.TestCase):
    def setUp(self):
        self.run_id = "sbi-ha-" + "1" * 24
        self.docker = Docker(self.run_id)
        self.docker.command = Mock()

    def test_writes_only_files_inside_container(self):
        for path in ("/etc/foo", "tmp/../foo", "tmp//foo", "../foo", "foo/.", "a:b"):
            with self.subTest(path=path), self.assertRaises(Failure):
                archive({path: b"bad"})
        data = archive({**seed_files(), "opt/lab/patroni.json": b"{}"})
        with tarfile.open(fileobj=io.BytesIO(data)) as stream:
            self.assertEqual(len(stream.getnames()), 7)
            self.assertEqual(stream.getmember("opt/lab/patroni.json").mode, 0o600)
            self.assertTrue(all(item.isfile() for item in stream))

    def test_local_engine_only(self):
        with patch.dict("os.environ", {"DOCKER_HOST": "tcp://some-host:2375"}, clear=True):
            with self.assertRaises(Failure):
                check_local_engine()
        with patch.dict("os.environ", {"DOCKER_HOST": "unix:///run/docker.sock"}, clear=True):
            check_local_engine()

    def test_does_not_attach_to_existing_resources(self):
        with self.assertRaises(Failure):
            Docker("production")
        with self.assertRaises(Failure):
            self.docker.create("probe", "true")
        self.docker.command.return_value = "existing"
        with self.assertRaises(Failure):
            self.docker.volume("my-data")
        with self.assertRaises(Failure):
            self.docker.create("seed", "true", mounts=[("/host", "/data", False)], offline=True)
        self.docker.command.assert_called_once_with("volume", "inspect", self.run_id + "-my-data", optional=True)

    def test_creates_only_offline_or_internal_containers_and_masks_secrets(self):
        self.docker.net = "f" * 64
        self.docker.command.side_effect = ["c" * 64, "ok"]
        self.docker.create("pg-a", "true", env={"PGPASSWORD": "not-in-argv"})
        args = self.docker.command.call_args_list[0].args
        self.assertEqual(args[args.index("--network") + 1], self.docker.net)
        self.assertEqual(args[args.index("--label") + 1], LABEL + "=" + self.run_id)
        self.assertIn("--pull=never", args)
        self.assertIn("--restart=no", args)
        self.assertIn("PGPASSWORD", args)
        self.assertTrue(set(IMAGES.values()).intersection(args))
        self.assertFalse(set(("--publish", "-p", "--privileged", "not-in-argv")).intersection(args))

    def test_cleanup_scopes_removal_and_refuses_wrong_volume_label(self):
        self.docker.containers = {"pg-a": "e" * 64}
        self.docker.volumes = [self.run_id + "-data"]
        self.docker.command.side_effect = ["ok", "different-run"]
        with self.assertRaises(Failure):
            self.docker.cleanup()
        self.assertEqual(self.docker.command.call_args_list[0].args,
                         ("container", "rm", "-f", "-v", "e" * 64))
        self.assertEqual(len(self.docker.command.call_args_list), 2)

    def test_shared_service_address_is_scoped_to_internal_network(self):
        self.docker.net = "d" * 64
        with self.assertRaisesRegex(Failure, "invalid private service"):
            self.docker.create("writer-a", "true", aliases=("writer",), offline=True)
        with self.assertRaisesRegex(Failure, "invalid private service"):
            self.docker.create("writer-a", "true", aliases=("example.com",))
        self.docker.command.side_effect = ["a" * 64, "started"]
        self.docker.create("writer-a", "true", aliases=("writer",))
        args = self.docker.command.call_args_list[0].args
        self.assertEqual([args[i + 1] for i, key in enumerate(args) if key == "--network-alias"],
                         ["writer-a", "writer"])

    def test_disconnect_requires_a_database_on_this_runs_sole_internal_network(self):
        self.docker.net = "a" * 64
        self.docker.containers = {"pg-a": "b" * 64, "probe": "c" * 64}
        with self.assertRaisesRegex(Failure, "invalid partition"):
            self.docker.isolate("probe")
        self.docker.command.assert_not_called()
        self.docker.command.side_effect = ["true " + self.run_id, "foreign"]
        with self.assertRaisesRegex(Failure, "exactly the lab network"):
            self.docker.isolate("pg-a")
        self.docker.command.side_effect = ["true " + self.run_id, self.docker.net, "", ""]
        self.docker.isolate("pg-a")
        self.assertEqual(self.docker.command.call_args_list[-2].args,
                         ("network", "disconnect", self.docker.net, "b" * 64))

    def test_lock_and_bad_artifact_fail_without_network(self):
        items = json.loads((LAB / "deps-aarch64.json").read_text())
        self.assertEqual(len(set(d["url"] for d in items)), len(items))
        for dep in items:
            self.assertRegex(dep["sha256"], "^[0-9a-f]{64}$")
            self.assertIsNotNone(URL.fullmatch(dep["url"]))
        with tempfile.TemporaryDirectory() as work, patch("subprocess.run") as process:
            dep = items[0]
            (Path(work) / dep["url"].split("/")[-1]).write_bytes(b"x" * dep["bytes"])
            with self.assertRaisesRegex(Failure, "digest mismatch"):
                dependencies(Path(work))
            process.assert_not_called()


class Topology(unittest.TestCase):
    def test_manager_renderer_reproduces_exercised_topologies(self):
        fixtures = LAB.parents[1] / "tests"
        for policy, path in (
            ("async", "ha/evidence/2026-12-13-rendered-standalone.json"),
            ("strict_sync", "replicas/evidence/2026-12-13-rendered-failover.json"),
        ):
            with self.subTest(policy=policy):
                report = json.loads((fixtures / path).read_text())
                self.assertTrue(report["cleaned"])
                if "takeover" in report:
                    report = report["takeover"]["database"]
                self.assertEqual(report["bootstrapPolicy"], policy)
                rendered = topology(report["run"], policy)
                canonical = json.dumps(rendered, sort_keys=True).encode()
                self.assertEqual(hashlib.sha256(canonical).hexdigest(), report["configSHA256"])
                self.assertNotIn(b'"password"', canonical)
                self.assertEqual([m["initialization"] for m in rendered["members"]],
                                 ["bootstrap", "standby_clone", "standby_clone"])

    def test_logical_streams_cannot_supply_physical_standbys(self):
        lab = Lab(Docker("sbi-ha-" + "f" * 24), {}, {})
        lab.sql = Mock(side_effect=["1", "realtime_replication_connection", "pg-c"])
        self.assertFalse(lab.streaming("pg-a", 2))
        self.assertIsNone(lab.sync("pg-a"))
        self.assertEqual(lab.sync("pg-a"), "pg-c")
        for call in lab.sql.call_args_list:
            self.assertIn("s.slot_type='physical'", call.args[1])
            self.assertIn("s.active_pid=r.pid", call.args[1])

    def test_no_fail_open_routing(self):
        cluster = topology("scope-x")["writer"]["static_resources"]["clusters"][0]
        self.assertEqual(cluster["common_lb_config"]["healthy_panic_threshold"]["value"], 0)
        self.assertTrue(cluster["close_connections_on_host_health_failure"])
        self.assertEqual(cluster["health_checks"][0]["http_health_check"]["path"], "/primary")
        endpoints = cluster["load_assignment"]["endpoints"][0]["lb_endpoints"]
        self.assertEqual([e["endpoint"]["address"]["socket_address"]["address"] for e in endpoints], list(NODES))
        self.assertTrue(all(e["endpoint"]["health_check_config"]["port_value"] == 8008 for e in endpoints))

    def test_per_run_scope_and_timeline(self):
        settings = config("scope-x", NODES[0], "fake")
        self.assertEqual(settings["scope"], "scope-x")
        self.assertEqual(len(settings["etcd3"]["hosts"]), 3)
        self.assertTrue(settings["bootstrap"]["dcs"]["check_timeline"])
        self.assertGreater(settings["bootstrap"]["dcs"]["maximum_lag_on_failover"], 0)

    def test_logical_consumer_allows_replay_but_not_missing_new_rows(self):
        lab = Lab(Docker("sbi-ha-" + "a" * 24), {}, {})
        lab.writes = [1, 2, 3]
        lab.consumed = 1

        def frame(number):
            return (b"I" + bytes(4) + b"N\x00\x02t" + (1).to_bytes(4, "big") +
                    str(number).encode() + b"t" + (36).to_bytes(4, "big") + lab.owner.encode()).hex()
        lab.sql = Mock(return_value="\n".join(map(frame, [1, 3])))
        with self.assertRaisesRegex(Failure, "missing logical insert"):
            lab.logical_events("pg-a")
        self.assertEqual(lab.consumed, 1)
        lab.sql = Mock(return_value="\n".join(map(frame, [1, 2, 3])))
        self.assertEqual(lab.logical_events("pg-a"), [1, 2, 3])
        self.assertEqual(lab.consumed, 3)

    def test_slot_wait_decodes_instead_of_skipping_pending_events(self):
        lab = Lab(Docker("sbi-ha-" + "c" * 24), {}, {})
        lab.writes = [1]
        lab.evidence = Mock()
        lab.slot_ready = Mock(side_effect=[False, True])
        lab.sql = Mock()
        lab.logical_events = Mock()
        with patch("scenarios.time.sleep"):
            lab.await_slots("pg-a", ["pg-b"])
        lab.evidence.assert_called_once()
        lab.logical_events.assert_called_once_with("pg-a")
        self.assertIn("pg_log_standby_snapshot()", lab.sql.call_args.args[1])
        self.assertNotIn("pg_replication_slot_advance", lab.sql.call_args.args[1])

    def test_unreachable_sql_does_not_prove_an_isolated_primary_has_stopped(self):
        lab = Mock()
        lab.d.state.return_value = "running"
        lab.role.return_value = None
        lab.d.run.return_value = None
        self.assertIsNone(isolated_role(lab, "pg-a"))
        lab.d.run.return_value = ""
        self.assertEqual(isolated_role(lab, "pg-a"), "stopped")
        lab.d.state.return_value = "exited"
        with self.assertRaisesRegex(Failure, "lost the direct local probe"):
            isolated_role(lab, "pg-a")

    def test_a_stale_slot_cannot_trigger_replacement_of_a_writable_member(self):
        lab = Mock()
        lab.sql.return_value = "t"
        lab.stable.return_value = True
        lab.role.return_value = "primary"
        with self.assertRaisesRegex(Failure, "cannot replace a former primary"):
            refresh_stale_slot(lab, "pg-b", 3)
        lab.d.act.assert_not_called()

    def test_promotion_before_old_primary_demotion_aborts(self):
        lab = Mock()
        lab.api.return_value = json.dumps({"primary_stop_timeout": 3, "ttl": TTL, "synchronous_mode": True,
                                           "synchronous_mode_strict": True})
        lab.sync.return_value = "pg-b"
        lab.d.state.return_value = "running"
        lab.role.side_effect = ["primary", "primary", "replica"]
        with self.assertRaisesRegex(Failure, "promotion without"):
            network_partition(lab, "pg-a", 2)
        self.assertEqual(lab.write.call_count, 1)
        lab.d.act.assert_not_called()

    def test_crash_aborts_on_changed_candidate_or_missing_ack(self):
        for candidate, replayed, reason in (("pg-c", True, "candidate changed"), ("pg-b", False, "replay every")):
            with self.subTest(reason=reason):
                lab = Mock()
                lab.sync.side_effect = ["pg-b", candidate]
                lab.sql.side_effect = ["", "paused", "", "0/5000010", "880000"]
                lab.replicated.return_value = replayed
                with patch("scenarios.time.monotonic", side_effect=range(0, 1000, 50)):
                    with self.assertRaisesRegex(Failure, reason):
                        crash(lab, "pg-a", 2)
                lab.d.act.assert_not_called()

    def test_standalone_refuses_an_unverified_or_changed_source(self):
        lab = Mock(data={}, custom={})
        lab.stable.return_value = False
        with self.assertRaisesRegex(Failure, "stable"):
            standalone(lab, "pg-b")
        lab.d.volume.assert_not_called()
        lab.stable.side_effect = [True, False]
        lab.d.command.return_value = "0"
        with self.assertRaisesRegex(Failure, "source role changed"):
            standalone(lab, "pg-b")
        self.assertEqual(lab.d.create.call_count, 1)
        self.assertEqual(lab.d.create.call_args.args[0], "basebackup")

    def test_rejects_changed_identity_and_two_writers(self):
        lab = Lab(Docker("sbi-ha-" + "a" * 24), {}, {})
        lab.system = "123"
        lab.sql = Mock(return_value="456|f|off")
        with self.assertRaisesRegex(Failure, "identity changed"):
            lab.role(NODES[0])
        lab.majority = Mock(return_value=True)
        lab.lock = Mock(return_value=NODES[0])
        lab.role = Mock(side_effect=["primary", "replica", "primary"])
        with self.assertRaisesRegex(Failure, "multiple writable"):
            lab.stable(NODES[0])


if __name__ == "__main__":
    unittest.main()

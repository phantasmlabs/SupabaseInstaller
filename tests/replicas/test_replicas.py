"""Offline regression checks for the application replica lab."""
import base64
from collections import Counter
import importlib.util
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import Mock, patch

SCRIPT = Path(__file__).resolve().parents[2] / "scripts/run-replica-acceptance.py"
spec = importlib.util.spec_from_file_location("replicas", SCRIPT)
lab = importlib.util.module_from_spec(spec)
spec.loader.exec_module(lab)


class Replicas(unittest.TestCase):
    def test_new_pool_waits_for_seed_before_health_check(self):
        d = Mock()
        d.state.side_effect = ["running", "exited"]
        d.run.return_value = None
        with patch.object(lab, "setup", return_value=("password", "jwt")), \
             patch.object(lab, "sql"), patch.object(lab, "client") as client, \
             patch.object(lab.time, "sleep"):
            with self.assertRaisesRegex(lab.Failure, "pool stopped"):
                lab.exercise_sessions(d)
        client.assert_called_once_with(d, "users")
        d.run.assert_called_once_with("pool-a", "cat", "/tmp/tenant-checked", optional=True)
        boot = d.create.call_args.args[1]
        self.assertLess(boot.index("pooler.exs"), boot.index("tenant-checked"))
        self.assertLess(boot.index("tenant-checked"), boot.index("exec /app/bin/server"))

    def assert_request_totals(self, w):
        for field in ("postAttempts", "getAttempts", "postRetries", "getRetries", "recoveredWithoutRepost",
                      "confirmedConflicts", "conflicts", "retries", "retryWaitMs"):
            self.assertIn(field, w)
            self.assertIs(type(w[field]), int)
            self.assertGreaterEqual(w[field], 0)
        for field in ("postFailures", "getFailures", "failures"):
            self.assertIn(field, w)
            self.assertIsInstance(w[field], dict)
            for code, n in w[field].items():
                self.assertRegex(code, r"^(transport|408|5[0-9]{2})$")
                self.assertIs(type(n), int)
                self.assertGreater(n, 0)
        self.assertEqual(w["postAttempts"], w["confirmed"] + w["postRetries"])
        self.assertEqual(w["getAttempts"], w["postAttempts"] + w["getRetries"])
        self.assertEqual(w["getRetries"], sum(w["getFailures"].values()))
        self.assertEqual(Counter(w["postFailures"]) + Counter(w["getFailures"]), Counter(w["failures"]))
        self.assertEqual(w["retries"], sum(w["failures"].values()))
        self.assertLessEqual(w["retries"], 8 * w["confirmed"])
        self.assertEqual(w["confirmedConflicts"], w["conflicts"])
        # Every uncertain POST is eventually read back or followed by a new
        # POST. Some rows may be recovered by reading after a second attempt.
        read_back = sum(w["postFailures"].values()) - w["postRetries"]
        self.assertGreaterEqual(read_back, w["recoveredWithoutRepost"])
        self.assertLessEqual(read_back + w["confirmedConflicts"], w["confirmed"])

    def test_recorded_replica_receipts_and_sessions(self):
        files = Path(__file__).with_name("evidence")
        for name in ("2026-12-13-postgrest.json", "2026-12-13-rolling.json"):
            self.assertTrue((files / "reconnect" / name).is_file(), name)
        expected = ["steady", "lose-one", "lose-group", "degraded", "rejoined"]
        for path in sorted(files.rglob("*.json")):
            with self.subTest(path=path):
                content = path.read_text()
                self.assertNotRegex(content, r'(?i)password|postgres://|access_token|Bearer |eyJ[A-Za-z0-9_-]{16}')
                report = json.loads(content)
                self.assertTrue(report["cleaned"])
                self.assertEqual(report["scope"], "one-engine-synthetic")
                if "subscriptions" in report:
                    self.assertEqual([item["delivered"] for item in report["subscriptions"]], [11, 21])
                    self.assertTrue(all(s["otherUserHidden"] for s in report["subscriptions"]))
                    self.assertTrue(report["gapReconciled"])
                    self.assertTrue(all(p["transaction"] and p["session"] for p in report["pool"]))
                    if "takeover" in report:
                        change = report["takeover"]
                        self.assertIn(report["realtimeRecovery"], [
                            {"previousState": "running", "action": "none"},
                            {"previousState": "exited", "exitCode": 1, "action": "start-existing-container"},
                        ])
                        old, new = change["initial"], change["current"]
                        self.assertNotEqual(old, new)
                        self.assertEqual([p["primary"] for p in report["pool"]], [old, old, new, new])
                        self.assertEqual([p["host"] for p in report["pool"]], ["pool-a", "pool-b"] * 2)
                        self.assertEqual([s["host"] for s in report["subscriptions"]], ["rt-a", "rt-a"])
                        self.assertEqual(change["pinnedTransactionsLost"], [5432, 6543])
                        self.assertEqual(change["receiptsOnAllMembers"], [10, 11, 15, 20, 21])
                        self.assertTrue(change["samePoolAndRealtimeContainers"])
                        events = change["database"]["observations"]
                        before, crash, after, rejoined = [e for e in events if "timeline" in e or "stopped" in e]
                        self.assertEqual(before["writer"], old)
                        self.assertEqual(crash["stopped"], old)
                        self.assertEqual(crash["availableCandidate"], new)
                        self.assertLess(before["timeline"], after["timeline"])
                        self.assertLessEqual(crash["firstWriteAndAuthMs"], change["verifiedIncludingRecloneMs"])
                        self.assertEqual(rejoined["etcdLeaderKey"], new)
                        self.assertIn(old, rejoined["replicas"])
                        self.assertTrue(all(e["sameTokensAndRLS"] for e in (before, after, rejoined)))
                        if "tenantMigration" in report:
                            self.assertEqual(report["tenantMigration"], {
                                "templateRetained": old, "target": change["writerHost"],
                                "identityPreserved": True, "retryChanged": False,
                            })
                    else:
                        self.assertEqual([p["primary"] for p in report["pool"]], ["db"] * 3)
                        self.assertEqual([s["host"] for s in report["subscriptions"]], ["rt-a", "rt-b"])
                    continue
                self.assertTrue(report["identity"]["rls"] and report["identity"]["crossReplica"])
                if "rollout" in report:
                    self.assertEqual([w["name"] for w in report["loads"]], ["roll-rest-"+m for m in "abc"])
                    self.assertEqual(len(report["rollout"]), 3)
                    for action in report["rollout"]:
                        self.assertTrue(action["rejoined"])
                        self.assertEqual(set(action["servingDuringDrain"]),
                                         {"rest-a", "rest-b", "rest-c"} - {action["restarted"]})
                else:
                    self.assertTrue(report["identity"]["acceptedOriginalToken"])
                    self.assertEqual(report["edge"]["staleBuild"], ["edge-b"])
                    self.assertEqual(report["edge"]["rollback"], ["edge-a", "edge-b"])
                    self.assertEqual([s["phase"] for s in report["storage"] if s["passed"]], ["create", "loss", "delete"])
                    self.assertEqual([w["name"] for w in report["loads"]], expected)
                first = 2
                for w in report["loads"]:
                    self.assertEqual(w["start"], first)
                    self.assertEqual(w["count"], w["confirmed"])
                    self.assertEqual(w["count"], 8000 if "rollout" in report else {8: 400, 64: 3000}[w["concurrency"]])
                    self.assertEqual(w["missing"] + w["errors"] + w["duplicates"], 0)
                    self.assertEqual(sum(w["failures"].values()), w["retries"])
                    # Older evidence predates the per-request breakdown.
                    if path.parent == files / "reconnect" or "postAttempts" in w:
                        self.assert_request_totals(w)
                    if path.parent == files / "reconnect":
                        self.assertEqual(w["concurrency"], 64)
                        self.assertEqual(w["paceMs"], 60 if "rollout" in report else 0)
                        if "rollout" in report:
                            self.assertEqual((w["postAttempts"], w["getAttempts"]), (8000, 8000))
                            self.assertEqual(w["retries"] + w["conflicts"], 0)
                    self.assertLessEqual(w["p50Ms"], w["p95Ms"])
                    self.assertLessEqual(w["p95Ms"], w["p99Ms"])
                    first += w["count"]

    def test_offline_client_requests(self):
        result = subprocess.run(["node", "--test", str(Path(__file__).with_name("client.test.cjs"))],
                                capture_output=True, text=True, timeout=30)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_invalid_request_totals_are_rejected(self):
        valid = dict(confirmed=5, postAttempts=6, getAttempts=7, postRetries=1, getRetries=1,
                     recoveredWithoutRepost=1, retries=3, confirmedConflicts=0, conflicts=0, retryWaitMs=301,
                     postFailures={"transport": 2}, getFailures={"503": 1}, failures={"transport": 2, "503": 1})
        self.assert_request_totals(valid)
        for field in valid:
            if field == "confirmed":
                continue
            incomplete = dict(valid)
            del incomplete[field]
            with self.subTest(missing=field), self.assertRaises(AssertionError):
                self.assert_request_totals(incomplete)
        for mismatch in ({"postAttempts": 7}, {"getAttempts": 6}, {"retries": 1}, {"getFailures": {"502": 1}},
                         {"recoveredWithoutRepost": 2}, {"conflicts": 1}, {"retryWaitMs": -1}):
            with self.subTest(mismatch=mismatch), self.assertRaises(AssertionError):
                self.assert_request_totals({**valid, **mismatch})

    def test_failed_journal_aborts_before_fault(self):
        docker = Mock()
        docker.containers = {"client": "test"}
        docker.run.return_value = json.dumps({"failed": "receipt journal write failed"})
        with self.assertRaisesRegex(lab.Failure, "receipt journal write failed"):
            lab.workload(docker, "test", 1, 2, ["rest-a"])
        docker.act.assert_not_called()

    def test_gateway_does_not_retry_or_route_to_unhealthy_instances(self):
        resources = json.loads(lab.gateway("expected"))["static_resources"]
        clusters = {c["name"]: c for c in resources["clusters"]}
        self.assertEqual(set(clusters), {"auth", "rest", "storage", "edge"})
        for name, cluster in clusters.items():
            self.assertEqual(cluster["common_lb_config"]["healthy_panic_threshold"]["value"], 0)
            probe, = cluster["health_checks"]
            self.assertEqual(probe["no_traffic_interval"], probe["interval"])
            endpoints = cluster["load_assignment"]["endpoints"][0]["lb_endpoints"]
            self.assertEqual(len(endpoints), 3 if name == "rest" else 2)
        check = clusters["edge"]["health_checks"][0]
        self.assertEqual(check["http_health_check"]["path"], "/health/expected")
        self.assertNotIn("retry_policy", json.dumps(resources))
        rollout = json.loads(lab.gateway("expected", rolling=True))["static_resources"]
        rest, = [c for c in rollout["clusters"] if c["name"] == "rest"]
        self.assertEqual(rest["health_checks"][0]["http_health_check"]["path"], "/rpc/ready")

    def test_fresh_short_lived_token_pair(self):
        first, second = [lab.token("test", role) for role in ("anon", "service_role")]
        self.assertNotEqual(first, second)
        payload = json.loads(base64.urlsafe_b64decode(second.split(".")[1] + "=="))
        self.assertEqual(payload["role"], "service_role")
        self.assertEqual(payload["exp"] - payload["iat"], 3600)

    def test_missing_ack_duplicate_and_extra_db_writes_fail(self):
        entries = list(range(1, 401))
        for ids, queried in ((entries[:-1], entries), (entries[:-1]+[1], entries),
                             (entries, entries[1:]), (entries, entries+[401])):
            with self.subTest(length=len(queried)):
                docker = Mock()
                docker.containers = {"client": "test"}
                docker.run.side_effect = [json.dumps({"confirmed": 400, "distinctUpstreams": 3}),
                                          "\n".join(str(n) + " 1" for n in ids),
                                          "\n".join(map(str, queried))]
                with self.assertRaisesRegex(lab.Failure, "reconciliation"):
                    lab.workload(docker, "test", 1, 2)

    def test_fault_must_overlap_requests(self):
        docker = Mock()
        docker.containers = {"client": "test"}
        docker.run.side_effect = ["1", None]
        with self.assertRaisesRegex(lab.Failure, "overlap"):
            lab.workload(docker, "test", 1, 2, ["rest-a"])
        docker.act.assert_called_once_with("kill", "rest-a")

    def test_pool_disconnect_before_injection_fails(self):
        import session_failover
        cluster = Mock()
        cluster.d.containers = {"probe": "disposable-probe"}
        cluster.sql.return_value = "1"
        cluster.d.run.side_effect = ["", None]
        with patch.object(session_failover, "crash") as crash:
            with self.assertRaisesRegex(lab.Failure, "before the fault"):
                session_failover.takeover(cluster)
            crash.assert_not_called()
        self.assertEqual(cluster.d.command.call_count, 2)
        for cmd in cluster.d.command.call_args_list:
            self.assertIn("BEGIN READ ONLY", cmd.args[-1])

    def test_changed_leader_after_resubscription_fails(self):
        import session_failover
        cluster = Mock()
        cluster.sql.return_value = "10,11,15,20,21"
        cluster.stable.return_value = False
        with self.assertRaisesRegex(lab.Failure, "role or identity"):
            session_failover.finish(cluster, "pg-b", 0)

    def test_realtime_only_restarts_the_confirmed_exited_container(self):
        import session_failover
        docker = Mock()
        docker.containers = {"rt-a": "test-only"}
        docker.state.return_value = "running"
        self.assertEqual(session_failover.resume_realtime(docker, "rt-a")["action"], "none")
        for state, result in (("paused", ""), ("restarting", ""), ("exited", "137 true"), ("exited", "0 false")):
            docker.state.return_value = state
            docker.command.return_value = result
            with self.assertRaises(lab.Failure):
                session_failover.resume_realtime(docker, "rt-a")
        docker.act.assert_not_called()
        docker.command.return_value = "1 false"
        recovery = session_failover.resume_realtime(docker, "rt-a")
        self.assertEqual(recovery["action"], "start-existing-container")
        docker.act.assert_called_once_with("start", "rt-a")
        docker.create.assert_not_called()


if __name__ == "__main__":
    unittest.main()

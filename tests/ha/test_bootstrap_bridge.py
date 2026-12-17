"""Admission, rollback and report checks for the Manager-to-Docker lab bridge."""
import copy
from datetime import datetime, timedelta, timezone
import hashlib
import io
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts/ha-lab"))
from fixture import Failure, DB, ENVOY, IMAGES
from scenarios import topology
from staged import confirm, exercise, parse_fixture, unique_fields


class Bridge(unittest.TestCase):
    def setUp(self):
        self.scope = "sbi-ha-" + "1" * 32
        self.preview = topology(self.scope, "strict_sync")
        expiry = datetime.now(timezone.utc) + timedelta(minutes=12)
        self.stage = {"reservationId": "1" * 32, "id": "2" * 32, "state": "staged",
                      "expiresAt": expiry.strftime("%Y-%m-%dT%H:%M:%S.123456789Z"),
                      "members": [{"seat": n.upper(), "nodeId": n, "state": "verified",
                                   "sha256": n * 64} for n in "abc"]}

    def test_only_fixed_verified_attempt_is_accepted(self):
        data = {"stage": self.stage, "preview": self.preview}
        self.assertEqual(parse_fixture(json.dumps(data)), (self.stage, self.preview))
        with self.assertRaises(Failure):
            parse_fixture('{"stage":null,' + json.dumps(data)[1:])
        for change in [
            lambda s, p: s.update(expiresAt="2000-01-01T00:00:00Z"),
            lambda s, p: s.update(expiresAt="2100-01-01T00:00:00Z"),
            lambda s, p: s.update(state="discarding"),
            lambda s, p: s.update(reservationId="3" * 32),
            lambda s, p: s["members"].reverse(),
            lambda s, p: s["members"][1].update(sha256="a" * 64),
            lambda s, p: s["members"][2].update(state="pending"),
            lambda s, p: p["members"][0]["etcdArgs"].append("--unknown"),
            lambda s, p: p["members"][0]["patroni"]["bootstrap"]["dcs"].update(synchronous_node_count=True),
        ]:
            candidate = copy.deepcopy(data)
            change(candidate["stage"], candidate["preview"])
            with self.assertRaises(Failure):
                parse_fixture(json.dumps(candidate))

    def allocated_fixture(self):
        original = {"stage": self.stage, "preview": self.preview}
        data = {**original, "configSha256": "d" * 64}
        server = {"id": "1" * 32, "allocationId": "1" * 32, "scope": self.scope,
                  "slug": "bee", "generation": 1, "createdAt": "2026-12-13T00:00:00Z",
                  "configSha256": data["configSha256"], "members": []}
        for node in "abc":
            ports = {"http": 5429, "session": 5430, "transaction": 5431}
            if node in "ab":
                ports["writer"] = 5432
            server["members"].append({"seat": node.upper(), "nodeId": node, "generation": 1,
                                      "initialization": "bootstrap" if node == "a" else "standby_clone",
                                      "ports": ports, "replicas": {"gateway": 1, "supavisor": 1, "auth": 1,
                                                                  "postgrest": 1, "functions": 1, "storage": 1}})
        encoded = json.dumps(server, sort_keys=True, separators=(",", ":")).encode()
        server.update(state="prepared", manifestSha256=hashlib.sha256(encoded).hexdigest())
        data["server"] = server
        return data

    def test_workspace_requires_matching_server_seats_and_secure_runtime(self):
        data = self.allocated_fixture()
        self.assertRaises(Failure, parse_fixture, json.dumps(data), True, True)
        server = data["server"]
        data["workspace"] = {"id": "3" * 32, "state": "ready", "serverId": server["id"],
                             "manifestSha256": server["manifestSha256"], "members": self.stage["members"],
                             "createdAt": server["createdAt"], "updatedAt": server["createdAt"]}
        self.assertRaises(Failure, parse_fixture, json.dumps(data), True, True)
        data["preview"] = topology(self.scope, "strict_sync", workspace=True)
        stage, preview = parse_fixture(json.dumps(data), True, True)
        self.assertEqual(stage["workspace"]["id"], data["workspace"]["id"])
        self.assertIn("/run/supabase-ha/tls/peer.key", preview["members"][0]["etcdArgs"])
        self.assertRaises(Failure, parse_fixture, json.dumps(data), True)
        for change in (lambda w: w.update(serverId="4" * 32), lambda w: w.update(state="preparing"),
                       lambda w: w.update(manifestSha256="d" * 64), lambda w: w.update(id=self.stage["id"]),
                       lambda w: w["members"][2].update(state="pending"), lambda w: w["members"].reverse(),
                       lambda w: w["members"][1].update(path="/untrusted")):
            candidate = copy.deepcopy(data)
            change(candidate["workspace"])
            self.assertRaises(Failure, parse_fixture, json.dumps(candidate), True, True)
        data["preview"]["members"][0]["etcdArgs"].append("--unknown")
        self.assertRaises(Failure, parse_fixture, json.dumps(data), True, True)

    def test_allocation_fixture_requires_explicit_mode_and_snapshot_digest(self):
        original = {"stage": self.stage, "preview": self.preview}
        self.assertRaises(Failure, parse_fixture, json.dumps(original), True)
        self.assertRaises(Failure, parse_fixture, json.dumps({**original, "configSha256": "d" * 64}), True)
        data = self.allocated_fixture()
        server = data["server"]
        self.assertRaises(Failure, parse_fixture, json.dumps(data))
        stage, preview = parse_fixture(json.dumps(data), True)
        self.assertEqual(stage["configSha256"], data["configSha256"])
        self.assertEqual(stage["manifestSha256"], server["manifestSha256"])
        self.assertEqual(preview, self.preview)
        for change in (lambda s: s.update(state="retired"), lambda s: s.update(generation=True),
                       lambda s: s.update(manifestSha256="c" * 64), lambda s: s.update(slug="elsewhere"),
                       lambda s: s["members"][2]["ports"].update(writer=5432),
                       lambda s: s["members"][1].update(initialization="bootstrap"),
                       lambda s: s["members"][0]["replicas"].update(auth=False)):
            candidate = copy.deepcopy(data)
            change(candidate["server"])
            self.assertRaises(Failure, parse_fixture, json.dumps(candidate), True)
        for invalid in ("", None, "d" * 63, "UNKNOWN"):
            data["configSha256"] = invalid
            self.assertRaises(Failure, parse_fixture, json.dumps(data), True)

    def test_receipt_must_acknowledge_this_attempt(self):
        process = Mock(stdin=io.BytesIO())
        with patch("staged.receive", return_value=b"0" * 32), self.assertRaises(Failure):
            confirm(process, b"verify", b"SBI_HA_VERIFIED=", self.stage["id"])
        self.assertEqual(process.stdin.getvalue(), b"verify\n")

    @patch("sys.stderr", new_callable=io.StringIO)
    def test_only_expected_failure_with_complete_cleanup_permits_retry(self, _stderr):
        for mode in ("ok", "leftover", "failed-cleanup", "reuse", "unexpected", "expired", "no-fault"):
            with self.subTest(mode=mode):
                first, second, verify = Mock(), Mock(), Mock()
                first.name = second.name = self.scope
                first.label = second.label = "test=" + self.scope
                first.command.return_value = second.command.return_value = ""
                if mode == "leftover":
                    first.command.side_effect = ["", "", "", "", "a-volume"]
                if mode == "failed-cleanup":
                    first.cleanup.side_effect = Failure("cleanup")
                if mode == "expired":
                    verify.side_effect = [None, Failure("expired")]
                fault = Failure("injected after seed" if mode != "unexpected" else "unrelated failure")
                fault.seed_system_id = "1"
                outcomes = [fault if mode != "no-fault" else {}, {"systemID": "1" if mode == "reuse" else "2"}]
                with patch("staged.Docker", side_effect=[first, second]), patch("staged.check_packages"), \
                     patch("scenarios.staged_bootstrap", side_effect=outcomes) as boot:
                    if mode == "ok":
                        result = exercise({}, {}, self.stage, self.preview, verify)
                        self.assertEqual(result["systemID"], "2")
                        self.assertEqual(verify.call_count, 2)
                    else:
                        with self.assertRaises(Failure):
                            exercise({}, {}, self.stage, self.preview, verify)
                    first.cleanup.assert_called_once()
                    self.assertEqual(boot.call_count, 2 if mode in ("ok", "reuse") else 1)
                    if mode in ("ok", "expired", "reuse"):
                        second.cleanup.assert_called_once()


class BootstrapEvidence(unittest.TestCase):
    def test_staged_runs(self):
        files = sorted((Path(__file__).parent / "evidence/staged").glob("*.json"))
        self.assertIn("2026-12-13-allocated-workspace.json", [p.name for p in files])
        scopes = set()
        for path in files:
            with self.subTest(report=path.name):
                raw = path.read_text()
                self.assertNotRegex(raw, r"(?i)password|bearer |postgres://|eyJ[A-Za-z0-9_-]{12,}\.")
                report = json.loads(raw, object_pairs_hook=unique_fields)
                run = report["run"]
                self.assertRegex(run, "^sbi-ha-[0-9a-f]{32}$")
                self.assertNotIn(run, scopes)
                scopes.add(run)
                self.assertEqual(report["scope"], "single-engine-arm64-lab")
                self.assertEqual(report["images"], {k: IMAGES[k] for k in (DB, ENVOY)})
                self.assertEqual(report["bootstrapPolicy"], "strict_sync")
                workspace = "workspace" in path.name
                preview = topology(run, report["bootstrapPolicy"], workspace=workspace)
                digest = hashlib.sha256(json.dumps(preview, sort_keys=True).encode()).hexdigest()
                if workspace:
                    self.assertEqual(report["dcsTLS"]["configSHA256"], digest)
                    op = report["workspace"]
                    self.assertRegex(op["id"], "^[0-9a-f]{32}$")
                    self.assertNotIn(op["id"], [report["staging"]["reservation"], report["staging"]["attempt"]])
                    self.assertEqual(len(op["digests"]), 3)
                    self.assertEqual(len(set(op["digests"])), 3)
                    for value in op["digests"]:
                        self.assertRegex(value, "^[0-9a-f]{64}$")
                    self.assertIs(op["verifiedBeforeEachStart"], True)
                    self.assertIs(op["agentKeysSentToDocker"], False)
                    self.assertIs(op["removed"], True)
                    self.assertEqual(op["storage"], "temporary-docker-volumes")
                    self.assertIs(report["server"]["retired"], True)
                    self.assertIs(report["server"]["projectKeysSentToDocker"], False)
                    self.assertNotRegex(raw, r"(?i)ciphertext|nonce|jwtSecret|private key|BEGIN CERTIFICATE")
                else:
                    self.assertEqual(report["configSHA256"], digest)
                self.assertIs(report["cleaned"], True)
                self.assertEqual(report["independentVolumes"], 9)
                self.assertIs(report["sameSystemID"], True)
                self.assertEqual(report["writer"], "pg-a")
                self.assertEqual(report["replicas"], ["pg-b", "pg-c"])
                self.assertEqual(report["routes"], ["writer-a", "writer-b"])
                self.assertIn(report["synchronousStandby"], report["replicas"])
                self.assertEqual(report["confirmedRows"], len(report["writes"]))
                self.assertEqual([w["id"] for w in report["writes"]], list(range(1, 1 + report["confirmedRows"])))
                if path.name == "2026-12-13-bootstrap.json":
                    self.assertEqual(report["confirmedRows"], 1)
                else:
                    self.assertEqual(report["confirmedRows"], 2)
                    self.assertEqual([w["path"] for w in report["writes"]], report["routes"])
                    self.assertIn(report["restartedReplica"], report["replicas"])
                    stopped, = [e for e in report["observations"] if "stopped" in e]
                    self.assertEqual(stopped["stopped"], report["restartedReplica"])
                    self.assertEqual(stopped["confirmedRows"], 2)
                    self.assertNotEqual(stopped["synchronousStandby"], stopped["stopped"])
                    self.assertIs(report["sameVolumesAfterRestart"], True)
                    self.assertIs(report["strictSyncAfterRestart"], True)
                stage = report["staging"]
                self.assertEqual("sbi-ha-" + stage["reservation"], run)
                self.assertRegex(stage["attempt"], "^[0-9a-f]{32}$")
                self.assertEqual(len(set(stage["artifactSHA256"])), 3)
                for digest in stage["artifactSHA256"]:
                    self.assertRegex(digest, "^[0-9a-f]{64}$")
                for key in ("verifiedBeforeEachStart", "interruptedAfterSeed", "rollbackEmpty", "released"):
                    self.assertIs(stage[key], True)
                self.assertNotEqual(stage["interruptedSystemID"], report["systemID"])
                if "allocated" in path.name:
                    allocation = report["allocation"]
                    self.assertRegex(allocation["configSHA256"], "^[0-9a-f]{64}$")
                    for key in ("reopened", "stageRemovedBeforeStart", "replayMatched", "released"):
                        self.assertIs(allocation[key], True)

    def test_server_receipt_and_retirement(self):
        path = Path(__file__).parent / "evidence/staged/2026-12-13-allocated-server.json"
        raw = path.read_text()
        self.assertNotRegex(raw, r"(?i)ciphertext|nonce|jwtSecret|private key|serviceRoleKey|anonKey")
        report = json.loads(raw, object_pairs_hook=unique_fields)
        server = report["server"]
        self.assertRegex(server["manifestSHA256"], "^[0-9a-f]{64}$")
        self.assertNotEqual(server["manifestSHA256"], report["allocation"]["configSHA256"])
        self.assertIs(type(server["generation"]), int)
        self.assertEqual(server["generation"], 1)
        self.assertIs(server["projectKeysSentToDocker"], False)
        for key in ("reopened", "replayMatched", "verifiedBeforeEachStart", "releaseBlockedUntilRetirement",
                    "retired", "managerKeysRestored", "wrongManagerKeyRejected", "retiredEnvelopeUnavailable"):
            self.assertIs(server[key], True)

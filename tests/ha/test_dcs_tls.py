"""Bounded input, role separation and fault evidence checks for the offline DCS lab."""
import base64
import copy
import hashlib
import io
import json
from pathlib import Path
import sys
import tarfile
import threading
import unittest
from unittest.mock import Mock, patch

LAB = Path(__file__).resolve().parents[2] / "scripts/ha-lab"
sys.path.insert(0, str(LAB))
from dcs_tls import CLIENT_FILES, DCSTLS, ETCD_FILES, _decode, _transport, _unique, raft
from fixture import DB, DCS, ENVOY, IMAGES, NODES, WRITERS, Failure, archive
from scenarios import Lab, topology
from seat_load import CLIENTS, _check, _stream, reconcile

SCOPE = "sbi-ha-" + "19" * 16


def sample():
    files = {}
    for role in (*DCS, *NODES, "probe", "rejoin-a"):
        files[role] = {}
        for name in (ETCD_FILES if role in DCS else CLIENT_FILES):
            tag = "PRIVATE KEY" if name.endswith(".key") else "CERTIFICATE"
            value = f"-----BEGIN {tag}-----\n{role} {name}\n-----END {tag}-----\n"
            files[role][name] = base64.b64encode(value.encode()).decode()
    return files


class DCSChecks(unittest.TestCase):
    def test_separate_recipients_and_private_modes(self):
        tls = DCSTLS(SCOPE)
        secrets = set()
        for role in (*DCS, *NODES, "probe", "rejoin-a"):
            group = tls.files(role)
            with tarfile.open(fileobj=io.BytesIO(archive(group))) as tar:
                for entry in tar:
                    self.assertTrue(entry.name.startswith("opt/lab/tls/"))
                    if entry.name.endswith(".key"):
                        self.assertEqual(entry.mode, 0o600)
                        self.assertFalse(group[entry.name] in secrets)
                        secrets.add(group[entry.name])
            self.assertRaises(Failure, tls.files, role)
        self.assertEqual(len(secrets), 14)
        with patch("dcs_tls.subprocess.run") as run:
            for bad in ("..", SCOPE + "0", SCOPE.upper()):
                self.assertRaises(Failure, DCSTLS, bad)
            run.assert_not_called()

    def test_unexpected_file_path_key_or_recipient_fails_closed(self):
        data = sample()
        self.assertEqual(len(_decode(json.dumps(data))), 8)
        for mutate in (lambda d: d.pop("pg-a"), lambda d: d.update(other={}),
                       lambda d: d["probe"].update({"../server.key": "x"}),
                       lambda d: d["dcs-b"].pop("gateway.crt"),
                       lambda d: d["dcs-c"].update({"peer.key": d["pg-a"]["client.key"]}),
                       lambda d: d["pg-c"].update({"server-ca.crt": d["pg-c"]["client.key"]}),
                       lambda d: d["pg-a"].update({"client.key": "!"})):
            changed = copy.deepcopy(data)
            mutate(changed)
            self.assertRaises(Failure, _decode, json.dumps(changed))
        self.assertRaises(Failure, _decode, '{"probe":{},' + json.dumps(data)[1:])

    def test_no_plaintext_fallback(self):
        d = Mock()
        lab = Lab(d, {}, {})
        with patch("dcs_tls.subprocess.run", return_value=Mock(stdout=json.dumps(sample()))):
            lab.dcs_tls = DCSTLS(SCOPE)
        d.state.return_value = "running"
        d.run.return_value = None
        self.assertFalse(lab.majority())
        d.name = SCOPE
        self.assertIsNone(lab.lock())
        self.assertEqual(d.run.call_count, 6)
        for call in d.run.call_args_list:
            self.assertTrue(any(x.startswith("https://dcs-") for x in call.args))
            self.assertFalse(any(x.startswith("http://") for x in call.args))
            self.assertTrue({"--cert", "--key", "--cacert"}.issubset(call.args))
            self.assertNotIn("-k", call.args)
        self.assertRaises(Failure, DCSTLS.request, d, "untrusted", "health")

    def test_dns_timeouts_and_http_errors_are_not_tls_refusals(self):
        d = Mock()
        for receipt in ("000\n28", "certificate required\n000\n6", "certificate required\n401\n56",
                        "read failed\n000\n56", "certificate required\n000\n58", "200\n0", ""):
            d.run.return_value = receipt
            self.assertRaises(Failure, _transport, d, "probe", "test", [], "certificate required")
        d.run.return_value = "TLS alert certificate required\n000\n56"
        _transport(d, "probe", "test", [], "certificate required")
        d.run.return_value = "200\n0"
        _transport(d, "probe", "test", [], "accepted")

    def test_quorum_requires_distinct_voters_agreeing_on_cluster_leader_and_term(self):
        def status(i):
            return {"header": {"member_id": str(i), "cluster_id": "123"}, "leader": "2", "raftTerm": "3"}

        def vote(items):
            lab = Mock()
            lab.dcs_request.side_effect = [json.dumps(item) for item in items]
            return raft(lab, DCS)

        clean = [status(i) for i in (1, 2, 3)]
        self.assertEqual(vote(clean), (123, "dcs-b", 3, {1: "dcs-a", 2: "dcs-b", 3: "dcs-c"}))
        for mutate in (lambda s: s.pop("leader"), lambda s: s.update(leader="4"),
                       lambda s: s.update(raftTerm="4"), lambda s: s["header"].update(cluster_id="321")):
            changed = copy.deepcopy(clean)
            mutate(changed[1])
            self.assertIsNone(vote(changed))
        self.assertRaises(Failure, vote, [status(1), status(2), status(2)])
        self.assertRaises(Failure, vote, [{}, {}, {}])


class WriteStreams(unittest.TestCase):
    def test_uncertain_commit_retries_only_the_outstanding_payload(self):
        lab = Mock()
        ready, finish, cancel = threading.Event(), threading.Event(), Mock()
        cancel.is_set.return_value = False
        finish.set()
        lab.query.side_effect = [None, "recovered", "created", "created", "created"]
        times, delays, retries, replays = _stream(lab, 3, ready, finish, cancel)
        self.assertEqual((len(times), len(delays), retries, replays), (4, 4, 1, 1))
        self.assertTrue(ready.is_set())
        calls = lab.query.call_args_list
        self.assertEqual(calls[0], calls[1])
        self.assertNotEqual(calls[1], calls[2])
        self.assertIn("lane-3-1", calls[0].args[1])
        self.assertIn("ON CONFLICT (lane,seq) DO NOTHING", calls[0].args[1])
        for invalid in (["recovered"], [None, "created", "recovered"], [None, ""], ["created\nrecovered"]):
            lab.query.side_effect = invalid
            self.assertRaises(Failure, _stream, lab, 0, ready, finish, cancel)

    def test_same_count_with_different_ids_or_payload_does_not_reconcile(self):
        self.assertNotEqual(_check([2, 1]), _check([1, 2]))
        expected = b"0:1:lane-0-1,0:2:lane-0-2,1:1:lane-1-1"
        self.assertIn(hashlib.sha256(expected).hexdigest(), _check([2, 1]))
        lab = Mock(report={"seatLoad": {"confirmedByClient": [7] * CLIENTS}})
        lab.sql.return_value = "t"
        lab.query.side_effect = ["t", "f"]
        self.assertRaises(Failure, reconcile, lab)
        self.assertEqual([c.args[0] for c in lab.sql.call_args_list], list(NODES))
        self.assertEqual([c.args[0] for c in lab.query.call_args_list], list(WRITERS))


class DrillEvidence(unittest.TestCase):
    def test_combined_failure_report(self):
        report = self.check_report("2026-12-13-dcs-tls.json", CLIENTS)
        self.assertNotIn("retryComparison", report)

    def test_reconnect_comparison(self):
        runs = set()
        for name in ("2026-12-13-reconnect.json", "2026-12-13-reconnect-repeat.json"):
            with self.subTest(name=name):
                r = self.check_report(name, CLIENTS * 2)
                self.assertNotIn(r["run"], runs)
                runs.add(r["run"])
                load, comparison = r["seatLoad"], r["retryComparison"]
                self.assertGreater(comparison["fencedMs"], 0)
                groups = [comparison["fixed"], comparison["coordinated"]]
                for i, group in enumerate(groups):
                    counts = load["confirmedByClient"][i::2]
                    self.assertEqual(group["clients"], CLIENTS)
                    self.assertEqual(group["confirmedByClient"], counts)
                    self.assertEqual(group["confirmedRows"], sum(counts))
                    self.assertEqual(group["attempts"], sum(counts) + group["retries"])
                    self.assertEqual(group["attemptsPerRow"], round(group["attempts"] / sum(counts), 3))
                    self.assertTrue(0 < group["peakRetriesPerSecond"] <= group["retries"])
                    self.assertGreaterEqual(group["retries"], group["recoveredReceipts"])
                    self.assertGreater(group["totalRetryWaitMs"], 0)
                    self.assertGreater(group["totalQueryMs"], 0)
                    first = group["firstNewWriteByClientMs"]
                    self.assertEqual(len(first), CLIENTS)
                    self.assertGreaterEqual(min(first), comparison["fencedMs"])
                    self.assertEqual(group["firstNewWriteMs"], min(first))
                    self.assertEqual(group["allClientsWritingMs"], max(first))
                    self.assertLessEqual(max(first), r["staging"]["elapsedMs"])
                for field in ("confirmedRows", "retries", "recoveredReceipts"):
                    self.assertEqual(load[field], sum(g[field] for g in groups))

    def check_report(self, name, clients):
        raw = (Path(__file__).parent / "evidence/dcs" / name).read_text()
        self.assertNotRegex(raw, r"(?i)password|bearer |postgres://|private key|BEGIN CERTIFICATE|ciphertext|jwtSecret")
        r = json.loads(raw, object_pairs_hook=_unique)
        self.assertRegex(r["run"], "^sbi-ha-[0-9a-f]{32}$")
        self.assertEqual(r["scope"], "single-engine-arm64-lab")
        self.assertEqual(r["images"], {k: IMAGES[k] for k in (DB, ENVOY)})
        self.assertEqual(r["bootstrapPolicy"], "strict_sync")
        self.assertEqual(r["run"], "sbi-ha-" + r["staging"]["reservation"])
        tls, seat, load = r["dcsTLS"], r["seatLoss"], r["seatLoad"]
        for secure, section in ((False, r), (True, tls)):
            rendered = topology(r["run"], "strict_sync", dcs_tls=secure)
            expected = hashlib.sha256(json.dumps(rendered, sort_keys=True).encode()).hexdigest()
            self.assertEqual(section["configSHA256"], expected)
        self.assertNotEqual(tls["configSHA256"], r["configSHA256"])
        self.assertTrue(r["cleaned"] and r["allocation"]["released"] and r["server"]["retired"])
        self.assertRegex(r["server"]["manifestSHA256"], "^[a-f0-9]{64}$")
        self.assertRegex(r["allocation"]["configSHA256"], "^[a-f0-9]{64}$")
        self.assertIs(r["server"]["managerKeysRestored"], True)
        self.assertIs(r["server"]["verifiedBeforeEachStart"], True)
        self.assertIs(r["server"]["retiredEnvelopeUnavailable"], True)
        self.assertIs(r["server"]["projectKeysSentToDocker"], False)
        self.assertTrue(r["staging"]["rollbackEmpty"] and r["staging"]["verifiedBeforeEachStart"])
        self.assertEqual(tls["checkedMembers"], list(DCS))
        for key in ("clientAuth", "peerAuth", "plaintextRejected", "missingCertificateRejected",
                    "wrongServerNameRejected", "wrongPeerCARejected", "sameVoters"):
            self.assertIs(tls[key], True)
        self.assertGreater(tls["newTerm"], tls["oldTerm"])
        self.assertNotEqual(tls["stoppedLeader"], tls["newLeader"])
        self.assertTrue({tls["stoppedLeader"], tls["newLeader"]}.issubset(DCS))
        vote, = (e for e in r["observations"] if "stoppedVoter" in e)
        self.assertGreater(vote["observedMs"], 30000)
        self.assertEqual(vote["confirmedRows"], 4)
        refusal, = (e for e in r["observations"] if "failedWritePaths" in e)
        self.assertEqual(refusal["failedWritePaths"], 5)
        self.assertGreater(refusal["observedMs"], 30000)
        self.assertEqual(seat["stoppedTogether"], ["pg-a", "dcs-a", "writer-a"])
        self.assertIn(seat["promoted"], NODES[1:])
        self.assertGreater(seat["newTimeline"], seat["oldTimeline"])
        self.assertGreaterEqual(seat["firstCommitMs"], seat["observedReadyMs"])
        self.assertTrue(seat["oldDisksIsolated"] and seat["freshClone"])
        self.assertEqual(seat["rejoinedAsReplica"], "pg-a")
        self.assertEqual((r["independentVolumes"], r["totalVolumes"]), (9, 11))
        self.assertEqual(r["writer"], tls["recoveredWriter"])
        self.assertEqual(set(r["replicas"]), set(NODES) - {r["writer"]})
        self.assertIn(r["synchronousStandby"], r["replicas"])
        self.assertEqual([w["id"] for w in r["writes"]], list(range(1, 8)))
        self.assertEqual(r["confirmedRows"], 7)
        self.assertEqual(load["clients"], clients)
        self.assertEqual(len(load["confirmedByClient"]), clients)
        self.assertGreaterEqual(min(load["confirmedByClient"]), 7)
        self.assertEqual(load["confirmedRows"], sum(load["confirmedByClient"]))
        self.assertGreaterEqual(load["retries"], load["recoveredReceipts"])
        self.assertLessEqual(load["p95Ms"], load["p99Ms"])
        self.assertLessEqual(load["p99Ms"], load["maxLogicalLatencyMs"])
        self.assertIs(load["verifiedAfterQuorumRecovery"], True)
        return r
